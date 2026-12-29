package codexvideo

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

func TestReadPartLimitedAvoidsEagerMaxFileAllocation(t *testing.T) {
	small := bytes.Repeat([]byte("a"), 1024)
	got, err := readPartLimited(bytes.NewReader(small), DefaultMaxFileBytes)
	if err != nil {
		t.Fatalf("readPartLimited failed: %v", err)
	}
	if !bytes.Equal(got, small) {
		t.Fatalf("readPartLimited bytes mismatch: len=%d, want %d", len(got), len(small))
	}
	if int64(cap(got)) > readPartInitialCap {
		t.Fatalf("cap(got) = %d, want <= %d (must not eagerly preallocate %d)", cap(got), readPartInitialCap, DefaultMaxFileBytes)
	}
}

func TestReadPartLimitedGrowsAndEnforcesLimit(t *testing.T) {
	t.Run("grows across multiple doublings without allocating maxFile", func(t *testing.T) {
		payload := bytes.Repeat([]byte("b"), 200<<10)
		got, err := readPartLimited(bytes.NewReader(payload), DefaultMaxFileBytes)
		if err != nil {
			t.Fatalf("readPartLimited failed: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("payload mismatch: len=%d, want %d", len(got), len(payload))
		}
		if int64(cap(got)) >= 1<<20 {
			t.Fatalf("cap(got) = %d, expected bounded growth well below 1 MiB", cap(got))
		}
	})

	t.Run("accepts exact limit and clamps capacity", func(t *testing.T) {
		const limit int64 = 150 << 10
		payload := bytes.Repeat([]byte("c"), int(limit))
		got, err := readPartLimited(bytes.NewReader(payload), limit)
		if err != nil {
			t.Fatalf("exact limit read failed: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("payload mismatch: len=%d, want %d", len(got), len(payload))
		}
		if int64(cap(got)) > limit {
			t.Fatalf("cap(got) = %d exceeds limit %d", cap(got), limit)
		}
	})

	t.Run("rejects limit plus one byte", func(t *testing.T) {
		for _, limit := range []int64{0, 128, readPartInitialCap, 150 << 10} {
			payload := bytes.Repeat([]byte("d"), int(limit)+1)
			_, err := readPartLimited(bytes.NewReader(payload), limit)
			if !errors.Is(err, errTooLarge) {
				t.Fatalf("limit=%d: err = %v, want errTooLarge", limit, err)
			}
		}
	})

	t.Run("zero limit accepts empty reader", func(t *testing.T) {
		got, err := readPartLimited(bytes.NewReader(nil), 0)
		if err != nil {
			t.Fatalf("zero limit empty read failed: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("len(got) = %d, want 0", len(got))
		}
	})
}

func TestUploadUnknownLengthSmallVideoAvoidsEagerMaxFileBackingArray(t *testing.T) {
	mp4 := mp4Fixtures(t)["faststart"]

	t.Run("default store trims to exact size", func(t *testing.T) {
		s := NewStore()
		defer stopTimer(s)
		body, ctype := multipartBody(t, videoParts(mp4)...)
		req := httptest.NewRequest(http.MethodPost, "/v1/files", io.NopCloser(body))
		req.ContentLength = -1
		req.Header.Set("Content-Type", ctype)
		c, rec := ctxFor(alice, req)
		s.Upload(c)
		if rec.Code != http.StatusOK {
			t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
		}
		id := ojson.GetBytes(rec.Body.Bytes(), "id").String()
		stored, ok := lookup(s, alice, id)
		if !ok || !bytes.Equal(stored, mp4) {
			t.Fatalf("stored file mismatch: ok=%v len=%d", ok, len(stored))
		}
		if cap(stored) != len(mp4) {
			t.Fatalf("cap(stored) = %d, want exact %d", cap(stored), len(mp4))
		}
		if u := usedBytes(s); u != int64(len(mp4)) {
			t.Fatalf("usedBytes = %d, want %d", u, len(mp4))
		}
	})

	t.Run("saturated budget still avoids 32 MiB backing array while preserving quota accounting", func(t *testing.T) {
		s := newStore(DefaultMaxFileBytes, DefaultMaxFileBytes, 16, time.Minute)
		defer stopTimer(s)
		body, ctype := multipartBody(t, videoParts(mp4)...)
		req := httptest.NewRequest(http.MethodPost, "/v1/files", io.NopCloser(body))
		req.ContentLength = -1
		req.Header.Set("Content-Type", ctype)
		c, rec := ctxFor(alice, req)
		s.Upload(c)
		if rec.Code != http.StatusOK {
			t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
		}
		id := ojson.GetBytes(rec.Body.Bytes(), "id").String()
		stored, ok := lookup(s, alice, id)
		if !ok || !bytes.Equal(stored, mp4) {
			t.Fatalf("stored file mismatch: ok=%v len=%d", ok, len(stored))
		}
		if int64(cap(stored)) > readPartInitialCap {
			t.Fatalf("cap(stored) = %d, want <= %d (must not allocate 32 MiB)", cap(stored), readPartInitialCap)
		}
		if u := usedBytes(s); u != DefaultMaxFileBytes {
			t.Fatalf("usedBytes = %d, want %d", u, DefaultMaxFileBytes)
		}
	})
}

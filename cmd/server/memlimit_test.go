package main

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func writeTempMemFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if errWrite := os.WriteFile(path, []byte(content), 0o600); errWrite != nil {
		t.Fatalf("write %s: %v", name, errWrite)
	}
	return path
}

func TestDetectCgroupMemoryLimitFromPaths(t *testing.T) {
	const hostMemInfo16GiB = "MemTotal:       16777216 kB\nMemFree:         8388608 kB\n"

	t.Run("cgroup v2 finite numeric limit", func(t *testing.T) {
		dir := t.TempDir()
		v2Path := writeTempMemFile(t, dir, "memory.max", "1073741824\n")
		v1Path := filepath.Join(dir, "missing-v1")
		memInfoPath := writeTempMemFile(t, dir, "meminfo", hostMemInfo16GiB)

		limit, source, ok := detectCgroupMemoryLimitFromPaths(v2Path, v1Path, memInfoPath)
		if !ok {
			t.Fatal("expected finite cgroup v2 limit to be detected")
		}
		if limit != 1073741824 {
			t.Fatalf("limit = %d, want 1073741824", limit)
		}
		if source != "cgroupv2" {
			t.Fatalf("source = %q, want %q", source, "cgroupv2")
		}
	})

	t.Run("cgroup v2 uncapped max", func(t *testing.T) {
		dir := t.TempDir()
		v2Path := writeTempMemFile(t, dir, "memory.max", "max\n")
		v1Path := writeTempMemFile(t, dir, "memory.limit_in_bytes", "536870912\n")
		memInfoPath := writeTempMemFile(t, dir, "meminfo", hostMemInfo16GiB)

		if limit, source, ok := detectCgroupMemoryLimitFromPaths(v2Path, v1Path, memInfoPath); ok {
			t.Fatalf("expected uncapped cgroup v2 max to return ok=false, got limit=%d source=%q", limit, source)
		}
	})

	t.Run("cgroup v2 huge sentinel rejected", func(t *testing.T) {
		dir := t.TempDir()
		v2Path := writeTempMemFile(t, dir, "memory.max", strconv.FormatInt(1<<50, 10)+"\n")

		if limit, source, ok := detectCgroupMemoryLimitFromPaths(v2Path, "", ""); ok {
			t.Fatalf("expected sentinel cgroup v2 limit to return ok=false, got limit=%d source=%q", limit, source)
		}
	})

	t.Run("cgroup v1 finite limit smaller than host MemTotal", func(t *testing.T) {
		dir := t.TempDir()
		v2Path := filepath.Join(dir, "missing-v2")
		v1Path := writeTempMemFile(t, dir, "memory.limit_in_bytes", "536870912\n")
		memInfoPath := writeTempMemFile(t, dir, "meminfo", hostMemInfo16GiB)

		limit, source, ok := detectCgroupMemoryLimitFromPaths(v2Path, v1Path, memInfoPath)
		if !ok {
			t.Fatal("expected finite cgroup v1 limit to be detected")
		}
		if limit != 536870912 {
			t.Fatalf("limit = %d, want 536870912", limit)
		}
		if source != "cgroupv1" {
			t.Fatalf("source = %q, want %q", source, "cgroupv1")
		}
	})

	t.Run("cgroup v1 huge uncapped sentinel rejected", func(t *testing.T) {
		dir := t.TempDir()
		v2Path := filepath.Join(dir, "missing-v2")
		v1Path := writeTempMemFile(t, dir, "memory.limit_in_bytes", "9223372036854771712\n")
		memInfoPath := writeTempMemFile(t, dir, "meminfo", hostMemInfo16GiB)

		if limit, source, ok := detectCgroupMemoryLimitFromPaths(v2Path, v1Path, memInfoPath); ok {
			t.Fatalf("expected uncapped cgroup v1 sentinel to return ok=false, got limit=%d source=%q", limit, source)
		}
	})

	t.Run("cgroup v1 limit equal to host MemTotal treated as uncapped", func(t *testing.T) {
		dir := t.TempDir()
		v2Path := filepath.Join(dir, "missing-v2")
		v1Path := writeTempMemFile(t, dir, "memory.limit_in_bytes", strconv.FormatInt(16<<30, 10)+"\n")
		memInfoPath := writeTempMemFile(t, dir, "meminfo", hostMemInfo16GiB)

		if limit, source, ok := detectCgroupMemoryLimitFromPaths(v2Path, v1Path, memInfoPath); ok {
			t.Fatalf("expected cgroup v1 limit >= host MemTotal to return ok=false, got limit=%d source=%q", limit, source)
		}
	})

	t.Run("cgroup v1 finite limit works when meminfo is missing", func(t *testing.T) {
		dir := t.TempDir()
		v2Path := filepath.Join(dir, "missing-v2")
		v1Path := writeTempMemFile(t, dir, "memory.limit_in_bytes", "536870912\n")
		memInfoPath := filepath.Join(dir, "missing-meminfo")

		limit, source, ok := detectCgroupMemoryLimitFromPaths(v2Path, v1Path, memInfoPath)
		if !ok || limit != 536870912 || source != "cgroupv1" {
			t.Fatalf("got (%d, %q, %v), want (536870912, cgroupv1, true)", limit, source, ok)
		}
	})
}

func expectedSoftMemoryLimit(limit int64) int64 {
	return int64(float64(limit) * defaultMemoryLimitRatio)
}

func TestComputeSoftMemoryLimit(t *testing.T) {
	tests := []struct {
		name           string
		containerLimit int64
		ratio          float64
		want           int64
		wantOK         bool
	}{
		{
			name:           "1 GiB at 85 percent",
			containerLimit: 1 << 30,
			ratio:          defaultMemoryLimitRatio,
			want:           expectedSoftMemoryLimit(1 << 30),
			wantOK:         true,
		},
		{
			name:           "exact 128 MiB floor allowed",
			containerLimit: minAutoMemoryLimitBytes,
			ratio:          defaultMemoryLimitRatio,
			want:           expectedSoftMemoryLimit(minAutoMemoryLimitBytes),
			wantOK:         true,
		},
		{
			name:           "below 128 MiB floor rejected",
			containerLimit: minAutoMemoryLimitBytes - 1,
			ratio:          defaultMemoryLimitRatio,
			want:           0,
			wantOK:         false,
		},
		{
			name:           "zero rejected",
			containerLimit: 0,
			ratio:          defaultMemoryLimitRatio,
			want:           0,
			wantOK:         false,
		},
		{
			name:           "at sentinel ceiling rejected",
			containerLimit: maxReasonableMemoryLimitBytes,
			ratio:          defaultMemoryLimitRatio,
			want:           0,
			wantOK:         false,
		},
		{
			name:           "invalid ratio rejected",
			containerLimit: 1 << 30,
			ratio:          0,
			want:           0,
			wantOK:         false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := computeSoftMemoryLimit(tt.containerLimit, tt.ratio)
			if ok != tt.wantOK {
				t.Fatalf("computeSoftMemoryLimit(%d, %v) ok = %v, want %v", tt.containerLimit, tt.ratio, ok, tt.wantOK)
			}
			if got != tt.want {
				t.Fatalf("computeSoftMemoryLimit(%d, %v) = %d, want %d", tt.containerLimit, tt.ratio, got, tt.want)
			}
		})
	}
}

func TestApplyDefaultMemoryLimitWith(t *testing.T) {
	t.Run("explicit GOMEMLIMIT takes precedence", func(t *testing.T) {
		dir := t.TempDir()
		v2Path := writeTempMemFile(t, dir, "memory.max", "1073741824\n")
		called := false
		lookup := func(key string) (string, bool) {
			if key == "GOMEMLIMIT" {
				return "512MiB", true
			}
			return "", false
		}

		got, applied := applyDefaultMemoryLimitWith("linux", lookup, v2Path, "", "", func(limit int64) int64 {
			called = true
			return limit
		})
		if applied || called || got != 0 {
			t.Fatalf("expected explicit GOMEMLIMIT to prevent override, got=(%d, %v) called=%v", got, applied, called)
		}
	})

	t.Run("empty GOMEMLIMIT env var allows auto detection", func(t *testing.T) {
		dir := t.TempDir()
		v2Path := writeTempMemFile(t, dir, "memory.max", "1073741824\n")
		var appliedLimit int64
		lookup := func(key string) (string, bool) {
			if key == "GOMEMLIMIT" {
				return "   ", true
			}
			return "", false
		}

		got, applied := applyDefaultMemoryLimitWith("linux", lookup, v2Path, "", "", func(limit int64) int64 {
			appliedLimit = limit
			return limit
		})
		want := expectedSoftMemoryLimit(1073741824)
		if !applied || got != want || appliedLimit != want {
			t.Fatalf("got=(%d, %v) appliedLimit=%d, want (%d, true)", got, applied, appliedLimit, want)
		}
	})

	t.Run("below minimum floor does not apply", func(t *testing.T) {
		dir := t.TempDir()
		v2Path := writeTempMemFile(t, dir, "memory.max", strconv.FormatInt(64<<20, 10)+"\n")
		called := false

		got, applied := applyDefaultMemoryLimitWith("linux", nil, v2Path, "", "", func(limit int64) int64 {
			called = true
			return limit
		})
		if applied || called || got != 0 {
			t.Fatalf("expected limit below floor to be skipped, got=(%d, %v) called=%v", got, applied, called)
		}
	})

	t.Run("non-linux skips cgroup detection", func(t *testing.T) {
		dir := t.TempDir()
		v2Path := writeTempMemFile(t, dir, "memory.max", "1073741824\n")
		called := false

		got, applied := applyDefaultMemoryLimitWith("darwin", nil, v2Path, "", "", func(limit int64) int64 {
			called = true
			return limit
		})
		if applied || called || got != 0 {
			t.Fatalf("expected non-linux to skip cgroup limit, got=(%d, %v) called=%v", got, applied, called)
		}
	})
}

func TestParseProcMemTotal(t *testing.T) {
	tests := []struct {
		name   string
		raw    string
		want   int64
		wantOK bool
	}{
		{
			name:   "standard kB entry",
			raw:    "MemTotal:       16777216 kB\nMemFree: 1024 kB\n",
			want:   16 << 30,
			wantOK: true,
		},
		{
			name:   "bytes without unit",
			raw:    "MemTotal: 4294967296\n",
			want:   4 << 30,
			wantOK: true,
		},
		{
			name:   "missing MemTotal",
			raw:    "MemFree: 1024 kB\n",
			want:   0,
			wantOK: false,
		},
		{
			name:   "malformed value",
			raw:    "MemTotal: notanumber kB\n",
			want:   0,
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseProcMemTotal(tt.raw)
			if ok != tt.wantOK || got != tt.want {
				t.Fatalf("parseProcMemTotal() = (%d, %v), want (%d, %v)", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

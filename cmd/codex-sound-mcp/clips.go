package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/regexp"
	log "github.com/sirupsen/logrus"
)

var (
	clipPattern = regexp.MustCompile("^[a-z2-7]{26}$")
	taskPattern = regexp.MustCompile(`\b(?:ag|audiogen)_[a-f0-9]{32}\b`)
)

func (s *server) generate(ctx context.Context, args arguments) ([]object, error) {
	a, err := s.proxy.selectAccount(ctx, "")
	if err != nil {
		return nil, err
	}
	name := "sound.generate_audio"
	params := object{"caption": object{"description": args.Prompt}, "seconds": args.Seconds}
	if args.VoiceID != "" {
		if _, errStock := s.proxy.stockVoices(ctx, a, args.VoiceID); errStock != nil {
			return nil, errStock
		}
		name = "sound.extend_audio"
		caption := struct {
			Description string `json:"description"`
			Language    string `json:"language,omitempty"`
		}{args.Prompt, strings.TrimSpace(args.Language)}
		params = object{
			"caption": caption, "seconds": args.Seconds, "voice_id": args.VoiceID,
			"transcript_mode": "transcript",
			"transcript":      []object{{"text": args.Transcript, "start": 0, "end": args.Seconds}},
		}
	}
	id := strings.ToLower(rand.Text())
	if errDir := os.Mkdir(filepath.Join(s.dir, id), 0700); errDir != nil {
		return nil, errors.New("Cannot create private clip directory")
	}
	result, err := s.proxy.sound(ctx, a, name, params)
	if err != nil {
		return nil, fmt.Errorf("Sound generation could not be confirmed, do not auto-retry: %w", err)
	}
	return s.save(ctx, id, a.Index, result)
}

func (s *server) resume(ctx context.Context, id string) ([]object, error) {
	dir := filepath.Join(s.dir, id)
	if _, err := os.Stat(filepath.Join(dir, "audio.wav")); err == nil {
		return s.preview(ctx, id, 0)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "receipt"))
	index, task, ok := strings.Cut(string(raw), "\n")
	if err != nil || !ok || index == "" || task == "" || taskPattern.FindString(task) != task {
		return nil, errors.New("No pending Sound receipt for this clip")
	}
	a, err := s.proxy.selectAccount(ctx, index)
	if err != nil {
		return nil, err
	}
	result, err := s.proxy.sound(ctx, a, "sound.get_audio_result", object{"task_id": task})
	if err != nil {
		return nil, err
	}
	return s.save(ctx, id, index, result)
}

func download(ctx context.Context, link string, size int64) ([]byte, error) {
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || !strings.HasSuffix(u.Hostname(), ".oaiusercontent.com") || size <= 0 || size > 64<<20 {
		return nil, errors.New("Unexpected Sound download location or size")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, errors.New("Invalid Sound download URL")
	}
	data, err := readResponse(req, size)
	if err != nil || int64(len(data)) != size {
		return nil, errors.New("Sound download failed or did not match its advertised size")
	}
	return data, nil
}

func (s *server) save(ctx context.Context, id, index string, res soundResult) ([]object, error) {
	dir := filepath.Join(s.dir, id)
	var text strings.Builder
	var wav, state []byte
	for _, c := range res.Content {
		if c.Type == "text" {
			text.WriteString(c.Text)
		}
	}
	status := text.String()
	if res.IsError || len(status) > 2000 || strings.Contains(status, "://") {
		return nil, errors.New("Sound could not complete the request. Do not retry automatically")
	}
	if task := taskPattern.FindString(status); task != "" {
		if err := os.WriteFile(filepath.Join(dir, "receipt"), []byte(index+"\n"+task), 0600); err != nil {
			return nil, errors.New("Cannot save Sound receipt")
		}
		status = strings.ReplaceAll(status, task, id)
	}
	for _, c := range res.Content {
		if c.Type != "resource_link" || (c.MimeType != "audio/wav" && c.MimeType != "application/octet-stream") {
			continue
		}
		data, err := download(ctx, c.Meta.Download, c.Size)
		if err != nil {
			return nil, fmt.Errorf("Recover clip_id %s with get_audio_result: %w", id, err)
		}
		if c.MimeType == "audio/wav" {
			wav = data
		} else {
			state = data
		}
	}
	if wav == nil && state == nil && status != "" {
		if _, err := os.Stat(filepath.Join(dir, "receipt")); err == nil {
			return []object{message("clip_id " + id + " — use get_audio_result to check this task. " + status)}, nil
		}
	}
	if len(wav) < 44 || string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" || len(state) == 0 {
		return nil, fmt.Errorf("Incomplete Sound result for clip_id %s", id)
	}
	// Publish the WAV last. A failed download or partial write remains recoverable.
	stage, err := os.MkdirTemp(dir, "download-")
	if err != nil {
		return nil, fmt.Errorf("Cannot stage clip_id %s", id)
	}
	defer func() {
		if errRemove := os.RemoveAll(stage); errRemove != nil {
			log.Warn("Cannot clean up Sound download")
		}
	}()
	if errWrite := os.WriteFile(filepath.Join(stage, "audio.dat"), state, 0600); errWrite != nil {
		return nil, fmt.Errorf("Cannot save extension data for clip_id %s", id)
	}
	if errWrite := os.WriteFile(filepath.Join(stage, "audio.wav"), wav, 0600); errWrite != nil {
		return nil, fmt.Errorf("Cannot save audio for clip_id %s", id)
	}
	for _, filename := range []string{"audio.dat", "audio.wav"} {
		if errRename := os.Rename(filepath.Join(stage, filename), filepath.Join(dir, filename)); errRename != nil {
			return nil, fmt.Errorf("Cannot publish clip_id %s", id)
		}
	}
	return s.preview(ctx, id, 0)
}

// Keep the full stereo WAV on disk. Bound inline model input independently
// of the requested duration, and let listeners seek to any later section.
func (s *server) preview(ctx context.Context, id string, offset float64) ([]object, error) {
	dir := filepath.Join(s.dir, id)
	wav := filepath.Join(dir, "audio.wav")
	if _, err := os.Stat(wav); err != nil {
		return nil, errors.New("No completed audio for this clip_id")
	}
	info := fmt.Sprintf("clip_id %s\nWAV %s\nExtension state %s", id, wav, filepath.Join(dir, "audio.dat"))
	return inlineAudio(ctx, dir, wav, offset, info)
}

func inlineAudio(ctx context.Context, dir, wav string, offset float64, info string) ([]object, error) {
	tmp, err := os.MkdirTemp(dir, "preview-")
	if err != nil {
		return nil, fmt.Errorf("%s\nCannot create preview directory", info)
	}
	defer func() {
		if errRemove := os.RemoveAll(tmp); errRemove != nil {
			log.Warn("Cannot clean up Sound preview")
		}
	}()
	out := filepath.Join(tmp, "preview.wav")
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-nostdin", "-v", "error", "-protocol_whitelist", "file", "-f", "wav",
		"-ss", strconv.FormatFloat(offset, 'f', -1, 64), "-i", wav, "-t", "8",
		"-af", "loudnorm=I=-19:TP=-2:LRA=10", "-ac", "1", "-ar", "24000", "-c:a", "pcm_s16le", out)
	if errRun := cmd.Run(); errRun != nil {
		return []object{message(info + "\nPreview unavailable. Check FFmpeg. Do not regenerate.")}, nil
	}
	data, err := os.ReadFile(out)
	if err != nil || len(data) <= 80 {
		return nil, fmt.Errorf("%s\nNo preview at that offset", info)
	}
	return []object{
		message(info + fmt.Sprintf("\nMono preview from %.2fs, up to 8s. Pass the audio block to audio() to listen.", offset)),
		{"type": "audio", "mimeType": "audio/wav", "data": base64.StdEncoding.EncodeToString(data)},
	}, nil
}

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/MoeForge/moego/base64"
	log "github.com/sirupsen/logrus"
)

type voice struct {
	ID          string `json:"voice_id"`
	Description string `json:"description"`
}

// Only expose the stock catalog, including when the client supplies a voice
// ID directly. Personal voices and account history stay private.
func (p proxy) stockVoices(ctx context.Context, a account, id string) ([]voice, error) {
	res, err := p.sound(ctx, a, "sound.list_voices", object{"source": "voicecaster"})
	if err != nil {
		return nil, err
	}
	voices := res.Structured.Voices
	if res.IsError || len(voices) == 0 {
		return nil, errors.New("VoiceCaster catalog unavailable")
	}
	if id != "" {
		for _, v := range voices {
			if v.ID == id {
				return []voice{v}, nil
			}
		}
		return nil, errors.New("Choose a stock voice_id from list_voices")
	}
	return voices, nil
}

func (s *server) voices(ctx context.Context, name string, args arguments) ([]object, error) {
	if args.Start < 0 || (name == "get_voice" && args.VoiceID == "") {
		return nil, errors.New("Invalid voice selection")
	}
	a, err := s.proxy.selectAccount(ctx, "")
	if err != nil {
		return nil, err
	}
	voices, err := s.proxy.stockVoices(ctx, a, args.VoiceID)
	if err != nil {
		return nil, err
	}
	if name == "get_voice" {
		res, errVoice := s.proxy.sound(ctx, a, "sound.get_voice", object{"voice_id": args.VoiceID, "include_preview": true})
		if errVoice != nil {
			return nil, errVoice
		}
		for _, c := range res.Content {
			if !res.IsError && c.Type == "audio" && c.MimeType == "audio/wav" && c.Data != "" {
				wav, errDecode := base64.StdEncoding.DecodeString(c.Data)
				if errDecode != nil {
					return nil, errors.New("Invalid VoiceCaster audio")
				}
				f, errCreate := os.CreateTemp(s.dir, "voice-*.wav")
				if errCreate != nil {
					return nil, errors.New("Cannot create voice preview")
				}
				defer func() {
					if errRemove := os.Remove(f.Name()); errRemove != nil {
						log.Warn("Cannot remove voice audition")
					}
				}()
				_, errWrite := f.Write(wav)
				errClose := f.Close()
				if errWrite != nil || errClose != nil {
					return nil, errors.New("Cannot write voice preview")
				}
				return inlineAudio(ctx, s.dir, f.Name(), 0, "VoiceCaster audition for "+args.VoiceID)
			}
		}
		return nil, errors.New("No audition returned for this voice")
	}
	query := strings.ToLower(args.Query)
	var lines []string
	for _, v := range voices {
		if strings.Contains(strings.ToLower(v.Description), query) {
			lines = append(lines, v.ID+"  "+v.Description)
		}
	}
	if args.Start >= len(lines) {
		return []object{message("No matching voices at this offset")}, nil
	}
	end := min(args.Start+12, len(lines))
	return []object{message(fmt.Sprintf("Stock voices %d–%d of %d\n%s", args.Start+1, end, len(lines), strings.Join(lines[args.Start:end], "\n")))}, nil
}

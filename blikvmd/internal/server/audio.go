package server

import (
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/alsa"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/audio"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/config"
)

// alsaSource adapts an ALSA capture to audio.Source.
type alsaSource struct{ *alsa.Capture }

func (s alsaSource) Read(buf []int16) (int, time.Time, error) {
	n, at, err := s.Capture.Read(buf)
	if errors.Is(err, alsa.ErrOverrun) {
		err = audio.ErrGap
	}
	return n, at, err
}

// setupAudio builds the audio hub from the configuration; nil when
// disabled. The sound card is looked up at every start of the capture,
// because its number can change when the capture chip reconnects.
func setupAudio(c config.Config, logger *slog.Logger) *audio.Hub {
	ac := c.Audio
	if !ac.Enabled {
		return nil
	}
	log := logger.With("sub", "audio")
	opt := audio.Options{Rate: 48000, Channels: 2, Frame: ac.Frame.Duration, Bitrate: ac.Bitrate * 1000,
		LowBitrate: ac.LowBitrate * 1000, Complexity: ac.Complexity, IdleStop: ac.IdleStop.Duration}
	open := func() (audio.Source, error) {
		pcm, ctl := ac.Device, ""
		if ac.Device == "auto" {
			card, err := alsa.FindCard("/", ac.USBID, c.Video.Device)
			if err != nil {
				return nil, err
			}
			pcm, ctl = card.Capture(), card.Control()
		} else if i := strings.Index(pcm, "pcmC"); i >= 0 {
			if j := strings.IndexByte(pcm[i:], 'D'); j > 0 {
				ctl = pcm[:i] + "controlC" + pcm[i+4:i+j]
			}
		}
		if ctl != "" {
			if changed, err := alsa.EnableCaptureSwitches(ctl); err != nil {
				log.Warn("could not check the capture switch", "err", err)
			} else if len(changed) > 0 {
				log.Info("turned on capture switches", "controls", changed)
			}
		}
		cp, err := alsa.OpenCapture(pcm, alsa.Config{Channels: opt.Channels, Rate: opt.Rate})
		if err != nil {
			return nil, err
		}
		per, buf := cp.Params()
		log.Info("audio opened", "device", pcm, "period_frames", per, "buffer_frames", buf)
		return alsaSource{cp}, nil
	}
	log.Info("audio enabled", "opus", audio.OpusLibrary, "bitrate", opt.Bitrate, "frame", opt.Frame)
	return audio.NewHub(open, audio.NewOpus, opt, log)
}

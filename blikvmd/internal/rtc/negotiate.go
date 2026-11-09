package rtc

import (
	"errors"
	"strings"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264enc"
)

// Hubs are the encoders a session can use: Main encodes Main profile
// (CABAC), Baseline Constrained Baseline (CAVLC). Main is nil when the
// server is set to Baseline only.
type Hubs struct {
	Main, Baseline *h264enc.Hub
}

// h264Format is one H.264 format of an offer.
type h264Format struct {
	pt             string
	profileLevelID string
	mode1          bool
}

// profileIdc returns profile_idc of the format, or 0.
func (f h264Format) profileIdc() string {
	if len(f.profileLevelID) != 6 {
		return ""
	}
	return f.profileLevelID[:2]
}

// parseH264 returns the H.264 formats of the first video section of an
// offer. A format without profile-level-id is Baseline at level 1
// (RFC 6184), "42000a".
func parseH264(offer string) []h264Format {
	var pts []string
	fmtp := map[string]string{}
	video := false
	for _, l := range strings.Split(offer, "\n") {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "m="):
			if video {
				return collect(pts, fmtp)
			}
			video = strings.HasPrefix(l, "m=video")
		case !video:
		case strings.HasPrefix(l, "a=rtpmap:"):
			pt, rest, ok := strings.Cut(strings.TrimPrefix(l, "a=rtpmap:"), " ")
			if ok && strings.HasPrefix(strings.ToLower(rest), "h264/") {
				pts = append(pts, pt)
			}
		case strings.HasPrefix(l, "a=fmtp:"):
			pt, rest, ok := strings.Cut(strings.TrimPrefix(l, "a=fmtp:"), " ")
			if ok {
				fmtp[pt] = strings.ToLower(rest)
			}
		}
	}
	return collect(pts, fmtp)
}

func collect(pts []string, fmtp map[string]string) []h264Format {
	out := make([]h264Format, 0, len(pts))
	for _, pt := range pts {
		f := h264Format{pt: pt, profileLevelID: "42000a"}
		for _, kv := range strings.Split(fmtp[pt], ";") {
			k, v, _ := strings.Cut(strings.TrimSpace(kv), "=")
			switch k {
			case "profile-level-id":
				f.profileLevelID = v
			case "packetization-mode":
				f.mode1 = v == "1"
			}
		}
		out = append(out, f)
	}
	return out
}

// Negotiation errors.
var (
	ErrNoH264 = errors.New("the browser offers no H.264 for WebRTC (Firefox needs its OpenH264 plugin, " +
		"see Settings, Extensions and themes, Plugins); use H.264 with WebCodecs or MJPEG instead")
	ErrMode0 = errors.New("the browser offers H.264 only with packetization-mode 0, which needs every " +
		"slice to fit one packet; the video engine codes one slice per picture")
	ErrNoProfile = errors.New("the browser offers no H.264 profile that blikvmd can send")
)

// choice is the stream a session gets and the profile-level-id it
// answers with.
type choice struct {
	hub            *h264enc.Hub
	main           bool
	profileLevelID string
}

// negotiate picks the best H.264 stream that the offer can decode: Main
// when it offers Main or High (a High decoder decodes Main), else
// Constrained Baseline when it offers Baseline (constrained or not; a
// Constrained Baseline stream is valid Baseline). Main and High decoders
// also decode Constrained Baseline, so a server without a Main encoder
// serves them Baseline. Only packetization mode 1 is used. The answer
// carries the offer's own profile-level-id, so the browser sees a format
// it offered.
func negotiate(offer string, h Hubs) (choice, error) {
	all := parseH264(offer)
	if len(all) == 0 {
		return choice{}, ErrNoH264
	}
	var base, main string
	for _, f := range all {
		if !f.mode1 {
			continue
		}
		switch f.profileIdc() {
		case "4d", "64":
			if main == "" || (f.profileIdc() == "4d" && main[:2] != "4d") {
				main = f.profileLevelID
			}
		case "42":
			if base == "" || (f.profileLevelID[2:4] == "e0" && base[2:4] != "e0") {
				base = f.profileLevelID
			}
		}
	}
	switch {
	case main != "" && h.Main != nil:
		return choice{hub: h.Main, main: true, profileLevelID: main}, nil
	case base != "" && h.Baseline != nil:
		return choice{hub: h.Baseline, profileLevelID: base}, nil
	case main != "" && h.Baseline != nil:
		return choice{hub: h.Baseline, profileLevelID: main}, nil
	case base == "" && main == "":
		for _, f := range all {
			if f.mode1 {
				return choice{}, ErrNoProfile
			}
		}
		return choice{}, ErrMode0
	}
	return choice{}, ErrNoProfile
}

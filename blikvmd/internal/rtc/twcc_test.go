package rtc

import (
	"testing"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
)

func TestTWCCSentHistoryStartsWithFirstPacket(t *testing.T) {
	const extensionID = 3
	const sequence = 42
	obs := &twccObserver{}
	forward := interceptor.RTPWriterFunc(func(h *rtp.Header, p []byte, _ interceptor.Attributes) (int, error) {
		return h.MarshalSize() + len(p), nil
	})
	writer := obs.BindLocalStream(&interceptor.StreamInfo{
		MimeType:            "video/H264",
		RTPHeaderExtensions: []interceptor.RTPHeaderExtension{{URI: sdp.TransportCCURI, ID: extensionID}},
	}, forward)
	if obs.sent != nil {
		t.Fatal("binding a stream allocated packet history before sending video")
	}

	header := &rtp.Header{Version: 2, Timestamp: 9000}
	if err := header.SetExtension(extensionID, []byte{0, sequence}); err != nil {
		t.Fatal(err)
	}
	payload := []byte{0x61}
	wantSize := header.MarshalSize() + len(payload)
	if n, err := writer.Write(header, payload, nil); err != nil || n != wantSize {
		t.Fatalf("write = (%d, %v), want (%d, nil)", n, err, wantSize)
	}
	if obs.sent == nil {
		t.Fatal("first packet did not allocate packet history")
	}
	if got := obs.sent[sequence]; got.at == 0 || int(got.size) != wantSize || got.ts != header.Timestamp {
		t.Fatalf("first packet not recorded correctly: %+v", got)
	}
}

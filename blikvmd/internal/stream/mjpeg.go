package stream

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/clock"
)

// Boundary separates the parts of the multipart MJPEG stream.
const Boundary = "blikvmdframe"

// ContentType is the Content-Type of the MJPEG stream.
const ContentType = "multipart/x-mixed-replace;boundary=" + Boundary

// Part headers that carry the frame sequence number and the capture time
// in Unix microseconds.
const (
	HeaderSeq         = "X-Frame-Seq"
	HeaderCaptureTime = "X-Capture-Time"
	HeaderDequeueTime = "X-Dequeue-Time"
	HeaderSendTime    = "X-Send-Time"
)

// WritePart writes one frame as a multipart part.
func WritePart(w io.Writer, f *Frame) error {
	jpeg := f.Data
	hdr := make([]byte, 0, 160)
	hdr = append(hdr, "--"+Boundary+"\r\nContent-Type: image/jpeg\r\nContent-Length: "...)
	hdr = strconv.AppendInt(hdr, int64(len(jpeg)), 10)
	hdr = append(hdr, "\r\n"+HeaderSeq+": "...)
	hdr = strconv.AppendUint(hdr, f.Seq, 10)
	hdr = append(hdr, "\r\n"+HeaderCaptureTime+": "...)
	hdr = strconv.AppendInt(hdr, clock.Micros(f.Time), 10)
	if !f.Dequeued.IsZero() {
		hdr = append(hdr, "\r\n"+HeaderDequeueTime+": "...)
		hdr = strconv.AppendInt(hdr, clock.Micros(f.Dequeued), 10)
	}
	hdr = append(hdr, "\r\n"+HeaderSendTime+": "...)
	hdr = strconv.AppendInt(hdr, clock.NowMicros(), 10)
	hdr = append(hdr, "\r\n\r\n"...)
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	if _, err := w.Write(jpeg); err != nil {
		return err
	}
	_, err := w.Write([]byte("\r\n"))
	return err
}

// Serve streams frames from b to w until the client leaves or ctx ends.
// sent, if not nil, is called after each frame is handed to the socket.
func Serve(ctx context.Context, w http.ResponseWriter, b *Broker, sent func()) {
	sub := b.Subscribe()
	defer sub.Close()
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", ContentType)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()
	for {
		select {
		case <-ctx.Done():
			return
		case f := <-sub.C():
			_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := WritePart(w, f); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
			if sent != nil {
				sent()
			}
		}
	}
}

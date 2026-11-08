package stream

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"time"
)

// Boundary separates the parts of the multipart MJPEG stream.
const Boundary = "blikvmdframe"

// ContentType is the Content-Type of the MJPEG stream.
const ContentType = "multipart/x-mixed-replace;boundary=" + Boundary

// WritePart writes one JPEG as a multipart part.
func WritePart(w io.Writer, jpeg []byte) error {
	hdr := make([]byte, 0, 96)
	hdr = append(hdr, "--"+Boundary+"\r\nContent-Type: image/jpeg\r\nContent-Length: "...)
	hdr = strconv.AppendInt(hdr, int64(len(jpeg)), 10)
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
func Serve(ctx context.Context, w http.ResponseWriter, b *Broker) {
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
			if err := WritePart(w, f.Data); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		}
	}
}

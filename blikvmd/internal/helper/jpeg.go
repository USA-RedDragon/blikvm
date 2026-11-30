package helper

import (
	"context"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/jpegq"
)

// JPEGTablesArgs are the arguments of OpJPEGTables. Quality 0 means the
// chip's stock tables.
type JPEGTablesArgs struct {
	Quality int `json:"quality"`
}

// jpegTables loads the JPEG tables of a quality into the capture chip.
// Only the chip's table port is written (volatile XDATA); the quality is
// bounded so that a busy picture stays below the chip's frame limit.
func (h *Helper) jpegTables(ctx context.Context, a JPEGTablesArgs) error {
	if a.Quality != jpegq.Stock && (a.Quality < jpegq.MinQuality || a.Quality > jpegq.MaxQuality) {
		return invalidf("quality must be 0 (stock) or %d to %d", jpegq.MinQuality, jpegq.MaxQuality)
	}
	h.jpegMu.Lock()
	defer h.jpegMu.Unlock()
	open := h.OpenJPEGPort
	if open == nil {
		open = func() (jpegq.PortCloser, error) { return jpegq.OpenChip(h.paths.P("/")) }
	}
	p, err := open()
	if err != nil {
		return opError{CodeNotFound, err}
	}
	defer p.Close()
	return jpegq.WriteTables(ctx, p, jpegq.TablesFor(a.Quality))
}

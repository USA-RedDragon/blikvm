package helper

import (
	"errors"
	"testing"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/jpegq"
)

type tablePort struct {
	addrs  map[uint16]int
	index  byte
	table  jpegq.Tables
	closed bool
}

func (p *tablePort) WriteXDATA(addr uint16, v byte) error {
	p.addrs[addr]++
	switch addr {
	case 0xf826:
		p.index = v
	case 0xf827:
		p.table[p.index] = v
	}
	return nil
}

func (p *tablePort) Close() error { p.closed = true; return nil }

func TestJPEGTables(t *testing.T) {
	e := newEnv(t)
	var p *tablePort
	e.h.OpenJPEGPort = func() (jpegq.PortCloser, error) {
		p = &tablePort{addrs: map[uint16]int{}}
		return p, nil
	}
	for _, q := range []int{jpegq.Stock, jpegq.MinQuality, 80, jpegq.MaxQuality} {
		e.ok(OpJPEGTables, JPEGTablesArgs{Quality: q}, nil)
		if p.table != jpegq.TablesFor(q) || !p.closed {
			t.Fatalf("quality %d: port has other tables or stayed open", q)
		}
		if len(p.addrs) != 2 || p.addrs[0xf826] != jpegq.TableLen || p.addrs[0xf827] != jpegq.TableLen {
			t.Fatalf("quality %d: writes %v", q, p.addrs)
		}
	}
	p = nil
	for _, q := range []int{-1, 1, jpegq.MinQuality - 1, jpegq.MaxQuality + 1, 100} {
		e.fails(OpJPEGTables, JPEGTablesArgs{Quality: q}, CodeInvalid)
	}
	e.fails(OpJPEGTables, map[string]any{"quality": 80, "addr": 0xf01f}, CodeInvalid)
	if p != nil {
		t.Fatal("opened the port for a refused request")
	}
	e.h.OpenJPEGPort = func() (jpegq.PortCloser, error) { return nil, errors.New("no hidraw node") }
	e.fails(OpJPEGTables, JPEGTablesArgs{Quality: 80}, CodeNotFound)
}

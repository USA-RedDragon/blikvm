//go:build linux

package atx

import (
	"fmt"
	"log/slog"

	"github.com/warthog618/go-gpiocdev"
)

type cdevLine struct{ l *gpiocdev.Line }

func (c cdevLine) Set(p bool) error {
	v := 0
	if p {
		v = 1
	}
	return c.l.SetValue(v)
}

func (c cdevLine) Get() (bool, error) {
	v, err := c.l.Value()
	return v != 0, err
}

func (c cdevLine) Close() error { return c.l.Close() }

func request(name string, opt gpiocdev.LineReqOption) (cdevLine, error) {
	chip, off, err := gpiocdev.FindLine(name)
	if err != nil {
		return cdevLine{}, fmt.Errorf("gpio line %q: %w", name, err)
	}
	l, err := gpiocdev.RequestLine(chip, off, opt, gpiocdev.WithConsumer("blikvmd"))
	if err != nil {
		return cdevLine{}, fmt.Errorf("gpio line %q (%s:%d): %w", name, chip, off, err)
	}
	return cdevLine{l}, nil
}

// LineNames names the GPIO lines in the device tree.
type LineNames struct {
	Power, Reset, PowerLED, HDDLED string
}

// OpenGPIO requests the lines by name. With dryRun the button lines are
// never requested and presses are only logged. Missing lines are logged and
// left nil.
func OpenGPIO(n LineNames, dryRun bool, log *slog.Logger) Lines {
	var ls Lines
	for _, in := range []struct {
		name string
		dst  *Input
	}{{n.PowerLED, &ls.PowerLED}, {n.HDDLED, &ls.HDDLED}} {
		if in.name == "" {
			continue
		}
		l, err := request(in.name, gpiocdev.AsInput)
		if err != nil {
			log.Warn("atx input unavailable", "err", err)
			continue
		}
		*in.dst = l
	}
	for _, out := range []struct {
		name string
		dst  *Output
	}{{n.Power, &ls.Power}, {n.Reset, &ls.Reset}} {
		if out.name == "" {
			continue
		}
		if dryRun {
			*out.dst = &DryRunOutput{Name: out.name, Log: log}
			continue
		}
		l, err := request(out.name, gpiocdev.AsOutput(0))
		if err != nil {
			log.Warn("atx output unavailable", "err", err)
			continue
		}
		*out.dst = l
	}
	return ls
}

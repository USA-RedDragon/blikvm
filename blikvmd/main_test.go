package main

import (
	"testing"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/v4l2"
)

func TestPickFPS(t *testing.T) {
	info := v4l2.Info{Modes: []v4l2.Mode{{Width: 1920, Height: 1080, FPS: []int{50, 30, 25, 20, 10}}, {Width: 1280, Height: 720, FPS: []int{60}}}}
	cases := []struct {
		w, h, want, got int
		ok              bool
	}{
		{1920, 1080, 30, 30, true},
		{1920, 1080, 40, 30, true},
		{1920, 1080, 60, 50, true},
		{1920, 1080, 5, 10, true},
		{1280, 720, 30, 60, true},
		{800, 600, 30, 30, false},
	}
	for _, c := range cases {
		got, ok := pickFPS(info, c.w, c.h, c.want)
		if got != c.got || ok != c.ok {
			t.Errorf("pickFPS(%dx%d@%d) = %d %v, want %d %v", c.w, c.h, c.want, got, ok, c.got, c.ok)
		}
	}
}

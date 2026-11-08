package config

import (
	"os"
	"reflect"
	"testing"
)

func TestExampleMatchesDefaults(t *testing.T) {
	b, err := os.ReadFile("../../config.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	c := Config{}
	if err := Parse(&c, string(b)); err != nil {
		t.Fatal(err)
	}
	d := Default()
	if err := d.finish(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c, d) {
		t.Fatalf("example differs from defaults:\n%+v\n%+v", c, d)
	}
}

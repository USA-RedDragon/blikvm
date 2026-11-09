package config

import (
	"os"
	"reflect"
	"testing"
)

func TestExampleMatchesDefaults(t *testing.T) {
	b, err := os.ReadFile("../../override.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	c, err := parse(t, string(b))
	if err != nil {
		t.Fatal(err)
	}
	if d := Default(); !reflect.DeepEqual(c, d) {
		t.Fatalf("example differs from defaults:\n%+v\n%+v", c, d)
	}
}

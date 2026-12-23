package main

import (
	"strings"
	"testing"
)

func TestBuildInfo(t *testing.T) {
	if info := buildInfo(); !strings.Contains(info, `"version":"development"`) {
		t.Fatal(info)
	}
}

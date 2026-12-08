package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/PeterSR/systemd-whilst/systemd/ipc"
	"github.com/PeterSR/whilst/engine"
)

// An import's error is shown once, under Facts, not again under Imported.
func TestPrintSharingDoesNotRepeatErrors(t *testing.T) {
	st := &ipc.Status{Status: engine.Status{Facts: []engine.FactStatus{
		{Name: "a", Kind: "import", Source: "a from whilst", Error: "whilst is not running"},
	}}}
	var b bytes.Buffer
	printSharing(&b, st)
	if !strings.Contains(b.String(), "a from whilst") || strings.Contains(b.String(), "not running") {
		t.Fatalf("got %q", b.String())
	}
}

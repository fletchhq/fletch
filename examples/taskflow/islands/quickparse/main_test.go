package main

import (
	"reflect"
	"testing"

	"github.com/fletchhq/fletch/examples/taskflow/app/quick"
	"github.com/fletchhq/fletch/examples/taskflow/islands/quickparse/wire"
	"github.com/fletchhq/fletch/live/wasm"
)

func TestIslandPreviewMatchesServerParse(t *testing.T) {
	main()
	layouts := wasm.StubLayouts()
	if layouts["draft"] != "s" || layouts["preview"] != "title:s,assignee:s,tags:S,due:s" {
		t.Fatalf("layouts = %v", layouts)
	}
	for _, line := range []string{"Fix login @chris #bug due:fri", "", "mail a@b.com #X #x", "due:2026-12-04"} {
		wasm.StubDeliver("draft", wasm.Marshal(wasm.String, line))
		sent := wasm.StubSent()
		if len(sent) != 1 || sent[0].Name != "preview" {
			t.Fatalf("%q sent %v", line, sent)
		}
		got, err := wasm.Unmarshal(wire.TaskCodec, sent[0].Value)
		if err != nil || !reflect.DeepEqual(got, quick.Parse(line)) {
			t.Fatalf("%q: island %+v, %v; server %+v", line, got, err, quick.Parse(line))
		}
	}
}

func TestTaskWireLayoutIsStable(t *testing.T) {
	got := wasm.Marshal(wire.TaskCodec, quick.Task{Title: "Fix", Assignee: "c", Tags: []string{"bug"}, Due: "fri"})
	want := []byte{
		3, 0, 0, 0, 'F', 'i', 'x',
		1, 0, 0, 0, 'c',
		1, 0, 0, 0, 3, 0, 0, 0, 'b', 'u', 'g',
		3, 0, 0, 0, 'f', 'r', 'i',
	}
	if string(got) != string(want) {
		t.Fatalf("layout changed: %v", got)
	}
}

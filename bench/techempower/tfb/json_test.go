package tfb

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/fletchhq/fletch/router/jsongen"
)

// TestGeneratedJSONIsCurrent: fletch_json.go is what fletch gen writes for
// this package today.
func TestGeneratedJSONIsCurrent(t *testing.T) {
	want, err := jsongen.File(".")
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(jsongen.FileName)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s is stale (%v); run fletch gen ./tfb", jsongen.FileName, err)
	}
}

func TestAppendJSONMatchesMarshal(t *testing.T) {
	ws := make(Worlds, 100)
	for i := range ws {
		ws[i] = World{ID: RandomID(), RandomNumber: -RandomID()}
	}
	for _, v := range []interface{ AppendJSON([]byte) []byte }{
		Message{Message: HelloWorld},
		Message{Message: `<script>"&"</script> フレームワーク`},
		World{ID: 1, RandomNumber: WorldRows},
		ws, Worlds{}, Worlds(nil),
	} {
		want, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if got := v.AppendJSON(nil); !bytes.Equal(got, want) {
			t.Errorf("%T: %s, want %s", v, got, want)
		}
	}
}

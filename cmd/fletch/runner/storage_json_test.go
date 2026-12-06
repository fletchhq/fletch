package runner

import (
	"strings"
	"testing"
)

func TestStorageErrorsNameTheDiskAndKey(t *testing.T) {
	storageProject(t)
	_, errOut, code := runCLI(t, "storage", "stat", "ghost.txt")
	if code != 1 || !strings.Contains(errOut, `object "ghost.txt" on disk "local" not found`) {
		t.Fatalf("exit %d %q", code, errOut)
	}

	out, errOut, code := runCLI(t, "storage", "stat", "ghost.txt", "--json")
	if e := jsonError(t, out); code != 1 || errOut != "" || e.Code != "not_found" || !strings.Contains(e.Message, `"ghost.txt"`) || !strings.Contains(e.Hint, "fletch storage ls") {
		t.Fatalf("exit %d %+v %q", code, e, errOut)
	}

	out, _, code = runCLI(t, "storage", "ls", "--disk", "nope", "--json")
	if e := jsonError(t, out); code != 1 || !strings.Contains(e.Message, `unknown disk "nope"`) {
		t.Fatalf("unknown disk: exit %d %+v", code, e)
	}

	out, _, code = runCLI(t, "storage", "stat", "--json")
	if e := jsonError(t, out); code != 2 || e.Code != "bad_arguments" {
		t.Fatalf("usage: exit %d %+v", code, e)
	}
}

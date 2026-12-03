package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
)

const storageConfigYAML = `app:
  url: http://localhost:3000
storage:
  default: local
  disks:
    local:
      driver: local
      root: data/local
      url: /_fletch/storage
      signing_secret: ${STORAGE_SIGNING_KEY:-SIGNSECRET123-0123456789}
    archive:
      driver: disk
      root: data/archive
    scratch:
      driver: memory
    assets:
      driver: minio
      endpoint: http://localhost:9000
      bucket: assets
      access_key_id: AKIAEXAMPLE
      secret_access_key: AWSSECRET456
    broken:
      driver: s3
`

func storageProject(t *testing.T) {
	t.Helper()
	credentialsDir(t)
	t.Setenv("FLETCH_ENV", "")
	t.Setenv("APP_ENV", "")
	t.Setenv("STORAGE_SIGNING_KEY", "")
	writeProject(t, map[string]string{"config/app.yaml": storageConfigYAML, "src/hello.txt": "hello storage\n", "src/pic.png": "\x89PNG\r\n\x1a\n"})
}

func decode[T any](t *testing.T, s string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, s)
	}
	return v
}

func TestStoragePutStatGetLsRm(t *testing.T) {
	storageProject(t)
	out := mustCLI(t, "storage", "put", "docs/hello.txt", "src/hello.txt", "--cache-control", "max-age=60", "--visibility", "private")
	if !strings.Contains(out, "put local:docs/hello.txt (14 bytes, text/plain") {
		t.Fatalf("put = %q", out)
	}
	mustCLI(t, "storage", "put", "docs/pic.png", "src/pic.png", "--content-type", "image/png", "--json")
	mustCLI(t, "storage", "put", "top.txt", "src/hello.txt")

	type meta struct {
		Key          string `json:"key"`
		Size         int64  `json:"size"`
		ContentType  string `json:"content_type"`
		SHA256       string `json:"sha256"`
		CacheControl string `json:"cache_control"`
		Visibility   string `json:"visibility"`
	}
	st := decode[struct {
		Disk string `json:"disk"`
		Meta meta   `json:"meta"`
	}](t, mustCLI(t, "storage", "stat", "docs/hello.txt", "--json"))
	if st.Disk != "local" || st.Meta.Size != 14 || st.Meta.SHA256 == "" || st.Meta.CacheControl != "max-age=60" || st.Meta.Visibility != "private" || !strings.HasPrefix(st.Meta.ContentType, "text/plain") {
		t.Fatalf("stat = %+v", st)
	}
	text := mustCLI(t, "storage", "stat", "docs/hello.txt")
	for _, want := range []string{"disk:", "local", "key:", "docs/hello.txt", "size:", "14", "sha256:", "cache-control:", "max-age=60"} {
		if !strings.Contains(text, want) {
			t.Errorf("stat text lacks %q:\n%s", want, text)
		}
	}

	root := decode[struct {
		Disk     string   `json:"disk"`
		Prefixes []string `json:"prefixes"`
		Objects  []meta   `json:"objects"`
	}](t, mustCLI(t, "storage", "ls", "--json"))
	if root.Disk != "local" || len(root.Prefixes) != 1 || root.Prefixes[0] != "docs/" || len(root.Objects) != 1 || root.Objects[0].Key != "top.txt" {
		t.Fatalf("ls root = %+v", root)
	}
	docs := decode[struct {
		Objects    []meta `json:"objects"`
		NextCursor string `json:"next_cursor"`
	}](t, mustCLI(t, "storage", "ls", "docs/", "--limit", "1", "--json"))
	if len(docs.Objects) != 1 || docs.NextCursor == "" {
		t.Fatalf("ls page 1 = %+v", docs)
	}
	next := decode[struct{ Objects []meta }](t, mustCLI(t, "storage", "ls", "docs/", "--limit", "1", "--cursor", docs.NextCursor, "--json"))
	if len(next.Objects) != 1 || next.Objects[0].Key == docs.Objects[0].Key {
		t.Fatalf("ls page 2 = %+v", next)
	}
	flat := decode[struct{ Objects []meta }](t, mustCLI(t, "storage", "ls", "--delimiter=", "--json"))
	if len(flat.Objects) != 3 {
		t.Fatalf("flat = %+v", flat)
	}
	table := mustCLI(t, "storage", "ls", "docs/")
	if !strings.Contains(table, "KEY") || !strings.Contains(table, "docs/hello.txt") || !strings.Contains(table, "docs/pic.png") {
		t.Fatalf("ls table:\n%s", table)
	}

	if got := mustCLI(t, "storage", "get", "docs/hello.txt"); got != "hello storage\n" {
		t.Fatalf("get stdout = %q", got)
	}
	if got := mustCLI(t, "storage", "get", "docs/hello.txt", "-"); got != "hello storage\n" {
		t.Fatalf("get - = %q", got)
	}
	mustCLI(t, "storage", "get", "docs/pic.png", "out.png")
	if b, _ := os.ReadFile("out.png"); string(b) != "\x89PNG\r\n\x1a\n" {
		t.Fatalf("get dest = %q", b)
	}

	rm := decode[struct {
		Deleted []string `json:"deleted"`
		Missing []string `json:"missing"`
	}](t, mustCLI(t, "storage", "rm", "docs/hello.txt", "nope.txt", "--json"))
	if len(rm.Deleted) != 1 || rm.Deleted[0] != "docs/hello.txt" || len(rm.Missing) != 1 || rm.Missing[0] != "nope.txt" {
		t.Fatalf("rm = %+v", rm)
	}
	if _, errOut, code := runCLI(t, "storage", "stat", "docs/hello.txt"); code != 1 || !strings.Contains(errOut, "not found") {
		t.Fatalf("stat after rm = %d %q", code, errOut)
	}
	if _, _, code := runCLI(t, "storage", "get", "docs/hello.txt"); code != 1 {
		t.Fatalf("get after rm = %d", code)
	}
}

func TestStorageDiskSelection(t *testing.T) {
	storageProject(t)
	mustCLI(t, "storage", "put", "a.txt", "src/hello.txt", "--disk", "archive")
	if _, err := os.Stat("data/archive/a.txt"); err != nil {
		t.Fatalf("archive disk file: %v", err)
	}
	if _, err := os.Stat("data/local/a.txt"); err == nil {
		t.Fatal("wrote to the default disk")
	}
	out := mustCLI(t, "storage", "ls", "--disk=archive", "--json")
	if !strings.Contains(out, `"disk": "archive"`) || !strings.Contains(out, "a.txt") {
		t.Fatalf("ls archive = %s", out)
	}
	if out := mustCLI(t, "storage", "ls", "--json"); strings.Contains(out, "a.txt") {
		t.Fatalf("default disk lists archive: %s", out)
	}
	_, errOut, code := runCLI(t, "storage", "ls", "--disk", "nope")
	if code != 1 || !strings.Contains(errOut, `unknown disk "nope"`) || !strings.Contains(errOut, "archive") {
		t.Fatalf("unknown disk = %d %q", code, errOut)
	}
	_, errOut, code = runCLI(t, "storage", "ls", "--disk", "broken")
	if code != 1 || !strings.Contains(errOut, "misconfigured") || !strings.Contains(errOut, "bucket") {
		t.Fatalf("broken disk = %d %q", code, errOut)
	}
}

func TestStoragePutFromStdin(t *testing.T) {
	storageProject(t)
	var out, errOut bytes.Buffer
	if code := storageCmd(context.Background(), []string{"put", "piped.txt", "-", "--content-type", "text/plain", "--json"}, strings.NewReader("from stdin"), &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), `"size": 10`) {
		t.Fatalf("put = %s", out.String())
	}
	if got := mustCLI(t, "storage", "get", "piped.txt"); got != "from stdin" {
		t.Fatalf("get = %q", got)
	}
}

func TestStorageRmManyAndPrefix(t *testing.T) {
	storageProject(t)
	for _, k := range []string{"x/1.txt", "x/2.txt", "x/sub/3.txt", "y/1.txt", "z.txt"} {
		mustCLI(t, "storage", "put", k, "src/hello.txt")
	}
	out := mustCLI(t, "storage", "rm", "z.txt", "y/1.txt")
	if !strings.Contains(out, "removed local:z.txt") || !strings.Contains(out, "removed local:y/1.txt") {
		t.Fatalf("rm many = %q", out)
	}
	js := decode[struct {
		Deleted int      `json:"deleted"`
		Prefix  []string `json:"prefixes"`
	}](t, mustCLI(t, "storage", "rm", "x/", "--prefix", "--json"))
	if js.Deleted != 3 || len(js.Prefix) != 1 {
		t.Fatalf("rm --prefix = %+v", js)
	}
	if out := mustCLI(t, "storage", "ls", "--delimiter=", "--json"); strings.Contains(out, ".txt") {
		t.Fatalf("objects left: %s", out)
	}
	mustCLI(t, "storage", "put", "keep.txt", "src/hello.txt")
	if _, errOut, code := runCLI(t, "storage", "rm", "", "--prefix"); code == 0 || !strings.Contains(errOut, "refusing") {
		t.Fatalf("empty prefix = %d %q", code, errOut)
	}
	if out := mustCLI(t, "storage", "ls"); !strings.Contains(out, "keep.txt") {
		t.Fatalf("keep.txt gone: %s", out)
	}
}

func TestStorageSign(t *testing.T) {
	storageProject(t)
	mustCLI(t, "storage", "put", "report.pdf", "src/hello.txt")
	type signed struct {
		Disk       string            `json:"disk"`
		Key        string            `json:"key"`
		Method     string            `json:"method"`
		URL        string            `json:"url"`
		TTLSeconds int64             `json:"ttl_seconds"`
		Headers    map[string]string `json:"headers"`
		Expires    string            `json:"expires"`
	}
	get := decode[signed](t, mustCLI(t, "storage", "sign", "report.pdf", "--ttl", "5m", "--json"))
	if get.Method != "GET" || get.TTLSeconds != 300 || !strings.HasPrefix(get.URL, "http://localhost:3000/_fletch/storage/report.pdf?") || !strings.Contains(get.URL, "sig=") || !strings.Contains(get.URL, "exp=") {
		t.Fatalf("sign get = %+v", get)
	}
	if out := mustCLI(t, "storage", "sign", "report.pdf"); !strings.HasPrefix(out, "http://localhost:3000/_fletch/storage/report.pdf?") {
		t.Fatalf("sign text = %q", out)
	}
	put := decode[signed](t, mustCLI(t, "storage", "sign", "new/up.bin", "--method", "put", "--content-type", "application/octet-stream", "--max-size", "1MiB", "--json"))
	if put.Method != "PUT" || !strings.Contains(put.URL, "max=1048576") || put.Headers["Content-Type"] != "application/octet-stream" || put.Expires == "" {
		t.Fatalf("sign put = %+v", put)
	}
	for _, out := range []string{get.URL, put.URL} {
		if strings.Contains(out, "SIGNSECRET123-0123456789") {
			t.Fatal("URL leaks the secret")
		}
	}

	s3 := decode[signed](t, mustCLI(t, "storage", "sign", "k.txt", "--disk", "assets", "--method", "PUT", "--json"))
	if !strings.Contains(s3.URL, "localhost:9000/assets/k.txt") || !strings.Contains(s3.URL, "X-Amz-Signature=") || strings.Contains(s3.URL, "AWSSECRET456") {
		t.Fatalf("sign s3 = %+v", s3)
	}

	mustCLI(t, "storage", "put", "report.pdf", "src/hello.txt", "--disk", "archive")
	_, errOut, code := runCLI(t, "storage", "sign", "report.pdf", "--disk", "archive")
	if code != 1 || !strings.Contains(errOut, "cannot sign URLs") {
		t.Fatalf("unsigned disk = %d %q", code, errOut)
	}
	if _, errOut, code := runCLI(t, "storage", "sign", "ghost.txt"); code != 1 || !strings.Contains(errOut, "not found") {
		t.Fatalf("missing = %d %q", code, errOut)
	}
	if _, _, code := runCLI(t, "storage", "sign", "report.pdf", "--method", "DELETE"); code != 2 {
		t.Fatalf("bad method = %d", code)
	}
	if _, _, code := runCLI(t, "storage", "sign", "report.pdf", "--ttl", "0s"); code != 2 {
		t.Fatalf("zero ttl = %d", code)
	}
	if _, _, code := runCLI(t, "storage", "sign", "report.pdf", "--content-type", "x/y"); code != 2 {
		t.Fatalf("GET with PUT options = %d", code)
	}
}

func TestStorageRejectsBadKeysAndUsage(t *testing.T) {
	storageProject(t)
	for _, k := range []string{"../x", "/abs", "a//b"} {
		if _, errOut, code := runCLI(t, "storage", "put", k, "src/hello.txt"); code != 1 || !strings.Contains(errOut, "invalid key") {
			t.Errorf("put %q = %d %q", k, code, errOut)
		}
		if _, _, code := runCLI(t, "storage", "stat", k); code != 1 {
			t.Errorf("stat %q = %d", k, code)
		}
	}
	for _, args := range [][]string{{"storage"}, {"storage", "bogus"}, {"storage", "stat"}, {"storage", "put", "k"}, {"storage", "rm"}, {"storage", "ls", "a", "b"}, {"storage", "put", "k", "f", "--visibility", "secret"}} {
		if _, _, code := runCLI(t, args...); code != 2 {
			t.Errorf("%v = %d, want 2", args, code)
		}
	}
}

func TestStorageDefaultsToLocalStorageDir(t *testing.T) {
	credentialsDir(t)
	if _, errOut, code := runCLI(t, "storage", "ls"); code != 1 || !strings.Contains(errOut, "no storage disks configured") {
		t.Fatalf("no config = %d %q", code, errOut)
	}
	writeProject(t, map[string]string{"storage/a.txt": "a", "src/hello.txt": "hello"})
	out := mustCLI(t, "storage", "ls", "--json")
	if !strings.Contains(out, `"disk": "local"`) || !strings.Contains(out, "a.txt") {
		t.Fatalf("default disk = %s", out)
	}
}

func TestStorageSplitConfigFile(t *testing.T) {
	credentialsDir(t)
	t.Setenv("STORAGE_SIGNING_KEY", "FROMENV-0123456789")
	writeProject(t, map[string]string{
		"config/storage.yaml": "default: main\ndisks:\n  main:\n    driver: local\n    root: files\n    signing_secret: ${STORAGE_SIGNING_KEY:-dev-signing-secret-16}\n",
		"src/a.txt":           "a",
	})
	mustCLI(t, "storage", "put", "a.txt", "src/a.txt")
	if _, err := os.Stat("files/a.txt"); err != nil {
		t.Fatal(err)
	}
	if out := mustCLI(t, "storage", "sign", "a.txt"); !strings.HasPrefix(out, "/_fletch/storage/main/a.txt?") {
		t.Fatalf("relative base without app.url = %q", out)
	}
}

func TestAxInspectStorageStatic(t *testing.T) {
	storageProject(t)
	for _, args := range [][]string{{"ax", "inspect", "storage", "--json"}, {"ax", "inspect", "storage"}} {
		out := mustCLI(t, args...)
		for _, leak := range []string{"SIGNSECRET123-0123456789", "AWSSECRET456", "AKIAEXAMPLE"} {
			if strings.Contains(out, leak) {
				t.Fatalf("%v leaks %s:\n%s", args, leak, out)
			}
		}
	}
	rep := decode[ax.StorageInspect](t, mustCLI(t, "ax", "inspect", "storage", "--json"))
	if rep.Source != "config" || rep.Default != "local" || len(rep.Disks) != 5 {
		t.Fatalf("storage = %+v", rep)
	}
	by := map[string]ax.DiskInspect{}
	for _, d := range rep.Disks {
		by[d.Name] = d
	}
	local := by["local"]
	if !local.Default || local.Provider != "storage.signed" || local.Settings["secret"] != "[redacted]" || local.Settings["inner_root"] == "" {
		t.Fatalf("local = %+v", local)
	}
	for _, c := range []string{"list", "copy", "batch_delete", "range", "options", "meta", "upload_signer"} {
		if !slices.Contains(local.Capabilities, c) {
			t.Errorf("local lacks capability %s: %v", c, local.Capabilities)
		}
	}
	if a := by["archive"]; a.Provider != "storage.disk" || slices.Contains(a.Capabilities, "upload_signer") || a.Default {
		t.Fatalf("archive = %+v", a)
	}
	if m := by["scratch"]; m.Provider != "storage.memory" {
		t.Fatalf("scratch = %+v", m)
	}
	s3 := by["assets"]
	if s3.Provider != "storage.s3" || s3.Settings["access_key"] != "[redacted]" || s3.Settings["secret_key"] != "[redacted]" || !slices.Contains(s3.Capabilities, "upload_signer") {
		t.Fatalf("assets = %+v", s3)
	}
	if b := by["broken"]; b.Error == "" || b.Provider != "" {
		t.Fatalf("broken = %+v", b)
	}

	full := mustCLI(t, "ax", "inspect", "--json")
	var all ax.InspectReport
	if err := json.Unmarshal([]byte(full), &all); err != nil {
		t.Fatal(err)
	}
	si := all.Subsystems["storage"]
	if si.Default != "local" || len(si.Disks) != 5 || strings.Contains(full, "SIGNSECRET123-0123456789") {
		t.Fatalf("full inspect storage = %+v", si)
	}
	if text := mustCLI(t, "ax", "inspect"); !strings.Contains(text, "storage (default local):") || !strings.Contains(text, "* local") {
		t.Fatalf("text inspect:\n%s", text)
	}
}

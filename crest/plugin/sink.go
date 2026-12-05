package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"mime"
	"os"
	"path"
	"path/filepath"
	"strings"
)

func refFor(data []byte) (hash, integrity string) {
	sum := sha256.Sum256(data)
	i := sha512.Sum384(data)
	return hex.EncodeToString(sum[:]), "sha384-" + base64.StdEncoding.EncodeToString(i[:])
}

func cleanExt(ext string) string { return strings.TrimPrefix(ext, ".") }

// DirAssetSink writes artifacts to a directory as <kind>.<hash8>.<ext> and
// resolves their logical names ("gen/<file>") to URLs under a prefix. It
// implements crest.AssetResolver, so it can be installed with
// crest.WithAssetResolver.
type DirAssetSink struct {
	dir, prefix string
}

// DirSink returns a sink that writes into dir and serves under urlPrefix.
func DirSink(dir, urlPrefix string) *DirAssetSink {
	return &DirAssetSink{dir: dir, prefix: strings.TrimSuffix(urlPrefix, "/")}
}

// Emit writes data to the sink's directory as <kind>.<hash>.<ext> and
// returns its reference. Emitting identical bytes again is a no-op.
func (s *DirAssetSink) Emit(ctx context.Context, kind, ext string, data []byte) (AssetRef, error) {
	if err := ctx.Err(); err != nil {
		return AssetRef{}, err
	}
	hash, integrity := refFor(data)
	name := kind + "." + hash[:8] + "." + cleanExt(ext)
	if err := writeAtomic(filepath.Join(s.dir, name), data); err != nil {
		return AssetRef{}, err
	}
	return AssetRef{Logical: "gen/" + name, Hash: hash, Integrity: integrity}, nil
}

// AssetURL maps "gen/<file>" to "<prefix>/<file>"; other names pass through.
func (s *DirAssetSink) AssetURL(logical string) string {
	if name, ok := strings.CutPrefix(logical, "gen/"); ok {
		return s.prefix + "/" + name
	}
	return logical
}

// writeAtomic writes data to name unless an identical file exists. Writers
// race through a temp file and rename, so readers never see a partial file.
func writeAtomic(name string, data []byte) error {
	if old, err := os.ReadFile(name); err == nil {
		if bytes.Equal(old, data) {
			return nil
		}
		return fmt.Errorf("plugin: %s exists with different content (hash prefix collision)", name)
	}
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(name), ".tmp-"+filepath.Base(name)+"-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		if werr != nil {
			return werr
		}
		return cerr
	}
	if err := os.Rename(tmp.Name(), name); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

type inlineSink struct{ max int }

// InlineSink returns a sink whose refs are data: URIs, for small artifacts
// or apps that serve no static files. Artifacts over maxBytes are an error.
func InlineSink(maxBytes int) AssetSink { return inlineSink{max: maxBytes} }

func (s inlineSink) Emit(ctx context.Context, kind, ext string, data []byte) (AssetRef, error) {
	if len(data) > s.max {
		return AssetRef{}, fmt.Errorf("plugin: inline %s artifact is %d bytes, over the %d byte limit", kind, len(data), s.max)
	}
	typ := mime.TypeByExtension(path.Ext("x." + cleanExt(ext)))
	if typ == "" {
		typ = "application/octet-stream"
	}
	hash, integrity := refFor(data)
	return AssetRef{
		Logical:   "data:" + typ + ";base64," + base64.StdEncoding.EncodeToString(data),
		Hash:      hash,
		Integrity: integrity,
	}, nil
}

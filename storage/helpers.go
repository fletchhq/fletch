package storage

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"mime"
	"net/http"
	"path"
	"strings"
)

const defaultListLimit = 1000

var errInvalidCursor = errors.New("storage: invalid list cursor")

// DetectContentType picks a Content-Type from the first bytes of an object
// (up to 512) and its key. A specific sniffed type wins; a generic one
// (binary, plain text, XML) gives way to the key's extension.
func DetectContentType(key string, head []byte) string {
	if len(head) > 512 {
		head = head[:512]
	}
	sniff := http.DetectContentType(head)
	generic := sniff == "application/octet-stream" || strings.HasPrefix(sniff, "text/plain") || strings.HasPrefix(sniff, "text/xml")
	if generic {
		if ext := mime.TypeByExtension(path.Ext(key)); ext != "" {
			return ext
		}
	}
	return sniff
}

func extContentType(key string) string {
	if ext := mime.TypeByExtension(path.Ext(key)); ext != "" {
		return ext
	}
	return "application/octet-stream"
}

// ETagFor returns the quoted ETag Fletch's own stores use for a hex digest.
func ETagFor(sha256Hex string) string { return `"` + sha256Hex + `"` }

type hashingReader struct {
	r    io.Reader
	h    hash.Hash
	head []byte
	n    int64
}

func newHashingReader(r io.Reader) *hashingReader {
	return &hashingReader{r: r, h: sha256.New()}
}

func (c *hashingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.h.Write(p[:n])
		if room := 512 - len(c.head); room > 0 {
			c.head = append(c.head, p[:min(n, room)]...)
		}
		c.n += int64(n)
	}
	return n, err
}

func (c *hashingReader) sum() string { return hex.EncodeToString(c.h.Sum(nil)) }

func cloneMeta(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	return maps.Clone(m)
}

// validatePrefix accepts "" and any prefix of a valid key, including one
// that ends in "/".
func validatePrefix(prefix string) (string, error) {
	if prefix == "" {
		return "", nil
	}
	if strings.ContainsAny(prefix, "\x00\\") || strings.HasPrefix(prefix, "/") {
		return "", ErrInvalidKey
	}
	parts := strings.Split(strings.TrimSuffix(prefix, "/"), "/")
	for i, p := range parts {
		if p == "." || p == ".." || (p == "" && i < len(parts)-1) {
			return "", ErrInvalidKey
		}
	}
	if len(parts[0]) == 2 && parts[0][1] == ':' {
		return "", ErrInvalidKey
	}
	return prefix, nil
}

func encodeCursor(last string) string { return base64.RawURLEncoding.EncodeToString([]byte(last)) }

func decodeCursor(c string) (string, error) {
	if c == "" {
		return "", nil
	}
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return "", errInvalidCursor
	}
	return string(b), nil
}

// paginate turns the sorted keys under prefix into one page of entries:
// object keys and, with a delimiter, common prefixes.
func paginate(keys []string, prefix string, opts ListOptions) (objs, prefixes []string, next string, err error) {
	after, err := decodeCursor(opts.Cursor)
	if err != nil {
		return nil, nil, "", err
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	count := 0
	var last string
	for _, k := range keys {
		entry, isPrefix := k, false
		if opts.Delimiter != "" {
			if i := strings.Index(k[len(prefix):], opts.Delimiter); i >= 0 {
				entry, isPrefix = k[:len(prefix)+i+len(opts.Delimiter)], true
			}
		}
		if after != "" && entry <= after {
			continue
		}
		if isPrefix && entry == last {
			continue
		}
		if count == limit {
			return objs, prefixes, encodeCursor(last), nil
		}
		if isPrefix {
			prefixes = append(prefixes, entry)
		} else {
			objs = append(objs, entry)
		}
		last = entry
		count++
	}
	return objs, prefixes, "", nil
}

// List returns one page of the objects under prefix.
func List(ctx context.Context, store Store, prefix string, opts ListOptions) (ListPage, error) {
	if l, ok := store.(Lister); ok {
		return l.List(ctx, prefix, opts)
	}
	return ListPage{}, fmt.Errorf("%w: %s cannot list", ErrUnsupported, store.Describe().Provider)
}

// StatMeta returns full metadata. A store without MetaStatter gets Stat
// with a Content-Type from the key's extension.
func StatMeta(ctx context.Context, store Store, key string) (ObjectMeta, error) {
	if s, ok := store.(MetaStatter); ok {
		return s.StatMeta(ctx, key)
	}
	info, err := store.Stat(ctx, key)
	if err != nil {
		return ObjectMeta{}, err
	}
	return ObjectMeta{Key: info.Key, Size: info.Size, ModTime: info.ModTime, ContentType: extContentType(info.Key)}, nil
}

// PutWithOptions writes an object with metadata. A store without
// OptionPutter gets a plain Put, and the options it cannot keep are lost.
func PutWithOptions(ctx context.Context, store Store, key string, r io.Reader, opts PutOptions) (ObjectMeta, error) {
	if p, ok := store.(OptionPutter); ok {
		return p.PutWithOptions(ctx, key, r, opts)
	}
	hr := newHashingReader(r)
	if err := store.Put(ctx, key, hr); err != nil {
		return ObjectMeta{}, err
	}
	meta, err := StatMeta(ctx, store, key)
	if err != nil {
		return ObjectMeta{}, err
	}
	meta.SHA256 = hr.sum()
	return meta, nil
}

// OpenRange opens length bytes from offset; length zero or less reads to
// the end. A store without RangeReader is read and skipped forward.
func OpenRange(ctx context.Context, store Store, key string, offset, length int64) (io.ReadCloser, ObjectMeta, error) {
	if rr, ok := store.(RangeReader); ok {
		return rr.OpenRange(ctx, key, offset, length)
	}
	meta, err := StatMeta(ctx, store, key)
	if err != nil {
		return nil, ObjectMeta{}, err
	}
	if err := checkRange(offset, meta.Size); err != nil {
		return nil, ObjectMeta{}, err
	}
	rc, err := store.Open(ctx, key)
	if err != nil {
		return nil, ObjectMeta{}, err
	}
	if _, err := io.CopyN(io.Discard, rc, offset); err != nil {
		rc.Close()
		return nil, ObjectMeta{}, err
	}
	return limitCloser(rc, length), meta, nil
}

func checkRange(offset, size int64) error {
	if offset < 0 || (offset >= size && !(offset == 0 && size == 0)) {
		return ErrInvalidRange
	}
	return nil
}

type readCloser struct {
	io.Reader
	io.Closer
}

func limitCloser(rc io.ReadCloser, length int64) io.ReadCloser {
	if length <= 0 {
		return rc
	}
	return readCloser{io.LimitReader(rc, length), rc}
}

func metaOptions(m ObjectMeta) PutOptions {
	return PutOptions{
		ContentType:        m.ContentType,
		CacheControl:       m.CacheControl,
		ContentDisposition: m.ContentDisposition,
		Visibility:         m.Visibility,
		Metadata:           cloneMeta(m.Metadata),
	}
}

// Copy copies srcKey to dstKey. A store without Copier is streamed through
// Open and PutWithOptions, keeping the metadata it can read.
func Copy(ctx context.Context, store Store, srcKey, dstKey string) error {
	if c, ok := store.(Copier); ok {
		return c.Copy(ctx, srcKey, dstKey)
	}
	if _, err := ValidateKey(dstKey); err != nil {
		return err
	}
	meta, err := StatMeta(ctx, store, srcKey)
	if err != nil {
		return err
	}
	rc, err := store.Open(ctx, srcKey)
	if err != nil {
		return err
	}
	defer rc.Close()
	_, err = PutWithOptions(ctx, store, dstKey, rc, metaOptions(meta))
	return err
}

// Move copies srcKey to dstKey and then deletes srcKey.
func Move(ctx context.Context, store Store, srcKey, dstKey string) error {
	if srcKey == dstKey {
		_, err := store.Stat(ctx, srcKey)
		return err
	}
	if err := Copy(ctx, store, srcKey, dstKey); err != nil {
		return err
	}
	return store.Delete(ctx, srcKey)
}

// DeleteMany removes keys. Missing keys are not an error.
func DeleteMany(ctx context.Context, store Store, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	if b, ok := store.(BatchDeleter); ok {
		return b.DeleteMany(ctx, keys)
	}
	return deleteEach(ctx, store, keys)
}

func deleteEach(ctx context.Context, store Store, keys []string) error {
	for _, k := range keys {
		if _, err := ValidateKey(k); err != nil {
			return fmt.Errorf("%w: %q", err, k)
		}
	}
	for _, k := range keys {
		if err := store.Delete(ctx, k); err != nil {
			return err
		}
	}
	return nil
}

// DeletePrefix removes every object under prefix and returns how many it
// removed. The prefix must not be empty: clearing a whole store takes an
// explicit loop.
func DeletePrefix(ctx context.Context, store Store, prefix string) (int, error) {
	if prefix == "" {
		return 0, fmt.Errorf("%w: DeletePrefix needs a non-empty prefix", ErrInvalidKey)
	}
	if _, err := validatePrefix(prefix); err != nil {
		return 0, err
	}
	n := 0
	opts := ListOptions{Limit: defaultListLimit}
	for {
		page, err := List(ctx, store, prefix, opts)
		if err != nil {
			return n, err
		}
		keys := make([]string, len(page.Objects))
		for i, o := range page.Objects {
			keys[i] = o.Key
		}
		if err := DeleteMany(ctx, store, keys); err != nil {
			return n, err
		}
		n += len(keys)
		if page.NextCursor == "" {
			return n, nil
		}
		opts.Cursor = page.NextCursor
	}
}

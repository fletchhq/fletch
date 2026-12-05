package config

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Encrypted credentials use this envelope, one line of ASCII:
//
//	FLETCHENC1:<base64 std, padded>(nonce[12] || AES-256-GCM ciphertext+tag[16])
//
// The version prefix is also the GCM additional data, so a ciphertext
// cannot be replayed under another version. Decrypt accepts one trailing
// newline and nothing else outside the envelope.
const envelopePrefix = "FLETCHENC1:"

const (
	credentialsFile = "credentials.yaml.enc"
	masterKeyFile   = "master.key"
	keyEnv          = "FLETCH_MASTER_KEY"
)

var (
	// ErrBadKey means the key is not 64 hex characters (32 bytes).
	ErrBadKey = errors.New("config: master key must be 64 hex characters (32 bytes)")
	// ErrBadEnvelope means the data is not a FLETCHENC1 envelope.
	ErrBadEnvelope = errors.New("config: not a FLETCHENC1 encrypted envelope")
	// ErrDecrypt means the key is wrong or the ciphertext was changed.
	ErrDecrypt = errors.New("config: decryption failed: wrong key or corrupted file")
	// ErrNoKey means no master key was found.
	ErrNoKey = errors.New("config: no master key found")
)

// GenerateKey returns a new random 32-byte key as 64 hex characters.
func GenerateKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func newGCM(hexKey string) (cipher.AEAD, error) {
	key, err := hex.DecodeString(strings.TrimSpace(hexKey))
	if err != nil || len(key) != 32 {
		return nil, ErrBadKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Encrypt seals plaintext with AES-256-GCM under a fresh random nonce and
// returns the FLETCHENC1 envelope followed by a newline.
func Encrypt(plaintext []byte, hexKey string) ([]byte, error) {
	gcm, err := newGCM(hexKey)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	sealed := gcm.Seal(nonce, nonce, plaintext, []byte(envelopePrefix[:len(envelopePrefix)-1]))
	out := make([]byte, 0, len(envelopePrefix)+base64.StdEncoding.EncodedLen(len(sealed))+1)
	out = append(out, envelopePrefix...)
	out = base64.StdEncoding.AppendEncode(out, sealed)
	return append(out, '\n'), nil
}

// Decrypt opens a FLETCHENC1 envelope. It returns ErrBadKey, ErrBadEnvelope
// or ErrDecrypt for a bad key, a malformed envelope, or a wrong key or
// changed ciphertext.
func Decrypt(envelope []byte, hexKey string) ([]byte, error) {
	gcm, err := newGCM(hexKey)
	if err != nil {
		return nil, err
	}
	s := strings.TrimSuffix(string(envelope), "\n")
	body, ok := strings.CutPrefix(s, envelopePrefix)
	if !ok || strings.ContainsAny(body, "\r\n") {
		return nil, ErrBadEnvelope
	}
	sealed, err := base64.StdEncoding.Strict().DecodeString(body)
	if err != nil || len(sealed) < gcm.NonceSize()+gcm.Overhead() {
		return nil, ErrBadEnvelope
	}
	nonce, ct := sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ct, []byte(envelopePrefix[:len(envelopePrefix)-1]))
	if err != nil {
		return nil, ErrDecrypt
	}
	return plain, nil
}

// ResolveKey finds the master key for the credentials of env in the config
// dir dir; env "" means the base credentials.yaml.enc. It returns the key
// and where it came from. The order is FLETCH_MASTER_KEY_<ENV> (per-env
// only), FLETCH_MASTER_KEY, <dir>/credentials/<env>.key (per-env only),
// then <dir>/master.key.
func ResolveKey(dir, env string) (string, string, error) {
	return resolveKey(os.DirFS(dir), dir, env, os.LookupEnv)
}

func resolveKey(fsys fs.FS, label, env string, lookup func(string) (string, bool)) (string, string, error) {
	var envVars []string
	if env != "" {
		envVars = append(envVars, keyEnv+"_"+envVarName(env))
	}
	envVars = append(envVars, keyEnv)
	for _, name := range envVars {
		if v, ok := lookup(name); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v), "env:" + name, nil
		}
	}
	var files []string
	if env != "" {
		files = append(files, path.Join("credentials", env+".key"))
	}
	files = append(files, masterKeyFile)
	for _, f := range files {
		b, err := fs.ReadFile(fsys, f)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		return strings.TrimSpace(string(b)), "file:" + joinLabel(label, f), nil
	}
	var want []string
	for _, f := range files {
		want = append(want, joinLabel(label, f))
	}
	return "", "", fmt.Errorf("%w: set %s or create %s", ErrNoKey, strings.Join(envVars, " or "), strings.Join(want, " or "))
}

// WriteKeyFile writes hexKey to path with mode 0600, atomically. It refuses
// to replace an existing file, so a key is never lost by accident.
func WriteKeyFile(path, hexKey string) error {
	if _, err := newGCM(hexKey); err != nil {
		return err
	}
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("config: %s: %w", path, fs.ErrExist)
	}
	return atomicWrite(path, []byte(strings.TrimSpace(hexKey)+"\n"), 0o600, true)
}

// WriteEncryptedFile encrypts plaintext and writes it to path atomically,
// keeping the mode of an existing file (0644 for a new one).
func WriteEncryptedFile(path string, plaintext []byte, hexKey string) error {
	env, err := Encrypt(plaintext, hexKey)
	if err != nil {
		return err
	}
	mode := fs.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	return atomicWrite(path, env, mode, false)
}

// ReadEncryptedFile reads and decrypts the envelope at path.
func ReadEncryptedFile(path, hexKey string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	plain, err := Decrypt(b, hexKey)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return plain, nil
}

func atomicWrite(path string, data []byte, mode fs.FileMode, exclusive bool) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if exclusive {
		// Link fails if path exists, closing the race between the caller's
		// existence check and the rename.
		if err := os.Link(name, path); err != nil {
			return err
		}
		return nil
	}
	return os.Rename(name, path)
}

// ValidateCredentialsYAML checks decrypted credentials: valid YAML holding
// at most one document, whose top level is a mapping with no duplicate keys
// at any depth, unless it is empty or only comments. An explicit null is
// rejected. fletch credentials edit runs it before encrypting, and Load
// runs it after decrypting.
func ValidateCredentialsYAML(data []byte) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	switch err := dec.Decode(&doc); {
	case errors.Is(err, io.EOF):
		return nil
	case err != nil:
		return fmt.Errorf("invalid YAML: %w", err)
	}
	var extra yaml.Node
	switch err := dec.Decode(&extra); {
	case err == nil:
		return errors.New("invalid YAML: more than one document (remove the extra --- separators)")
	case !errors.Is(err, io.EOF):
		return fmt.Errorf("invalid YAML: %w", err)
	}
	if len(doc.Content) == 0 {
		return nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return errors.New("invalid YAML: the top level must be a mapping")
	}
	return checkDuplicateKeys(root, "")
}

func checkDuplicateKeys(n *yaml.Node, path string) error {
	switch n.Kind {
	case yaml.MappingNode:
		seen := make(map[string]bool, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Kind == yaml.ScalarNode && k.Tag == "!!merge" {
				if err := checkDuplicateKeys(v, path); err != nil {
					return err
				}
				continue
			}
			p := k.Value
			if path != "" {
				p = path + "." + k.Value
			}
			if seen[k.Value] {
				return fmt.Errorf("invalid YAML: duplicate key %q (line %d)", p, k.Line)
			}
			seen[k.Value] = true
			if err := checkDuplicateKeys(v, p); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for i, c := range n.Content {
			if err := checkDuplicateKeys(c, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

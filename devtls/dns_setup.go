package devtls

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// DefaultDNSPort is where the fletch proxy's DNS responder listens.
const DefaultDNSPort = 53535

// Hosts-file fences around the lines fletch owns.
const (
	hostsBegin = "# BEGIN FLETCH"
	hostsEnd   = "# END FLETCH"
)

// ErrNeedsRoot is wrapped by DNSSetup errors for a file only root can
// write; the error text names the command to rerun with sudo.
var ErrNeedsRoot = errors.New("devtls: root is needed")

// DNSSetup points a development TLD at loopback. On macOS it writes
// /etc/resolver/<tld>, sending every name under the TLD to the DNS
// responder; elsewhere it keeps a fenced block of the linked sites in the
// hosts file, since a hosts file has no wildcards.
type DNSSetup struct {
	// GOOS picks the method; empty means runtime.GOOS.
	GOOS string
	// TLD is the development TLD; empty means "test".
	TLD string
	// Port is the DNS responder's port; zero means DefaultDNSPort.
	Port int
	// ResolverDir is macOS's resolver directory; empty means /etc/resolver.
	ResolverDir string
	// HostsFile is the hosts file; empty means the OS's own.
	HostsFile string
	// DryRun returns the change without writing it.
	DryRun bool
	// SudoCommand is the command a user reruns with sudo when a file
	// needs root, such as "fletch dns setup".
	SudoCommand string
}

// DNSChange is what Setup or Teardown changed, or would change.
type DNSChange struct {
	// Path is the file written or removed.
	Path string `json:"path"`
	// Content is the file's new content; empty when it is removed.
	Content string `json:"content,omitempty"`
	Removed bool   `json:"removed,omitempty"`
	// Changed is false when the file already said this.
	Changed bool `json:"changed"`
	DryRun  bool `json:"dry_run,omitempty"`
}

func (d DNSSetup) goos() string {
	if d.GOOS != "" {
		return d.GOOS
	}
	return runtime.GOOS
}

func (d DNSSetup) tld() string {
	if d.TLD == "" {
		return "test"
	}
	return strings.ToLower(strings.Trim(d.TLD, "."))
}

func (d DNSSetup) port() int {
	if d.Port == 0 {
		return DefaultDNSPort
	}
	return d.Port
}

// ResolverFile is the macOS resolver file of the TLD.
func (d DNSSetup) ResolverFile() string {
	dir := d.ResolverDir
	if dir == "" {
		dir = "/etc/resolver"
	}
	return filepath.Join(dir, d.tld())
}

// Hosts is the hosts file Setup edits off macOS.
func (d DNSSetup) Hosts() string {
	if d.HostsFile != "" {
		return d.HostsFile
	}
	if d.goos() == "windows" {
		root := os.Getenv("SystemRoot")
		if root == "" {
			root = `C:\Windows`
		}
		return filepath.Join(root, "System32", "drivers", "etc", "hosts")
	}
	return "/etc/hosts"
}

// UsesResolver reports whether the OS takes a per-TLD resolver, so every
// name under the TLD works without listing sites.
func (d DNSSetup) UsesResolver() bool { return d.goos() == "darwin" }

// Setup points the TLD at loopback. sites are the hosts a hosts file
// lists; with a resolver they are not needed.
func (d DNSSetup) Setup(sites []Site) (DNSChange, error) {
	if d.UsesResolver() {
		content := "# Written by fletch: names under ." + d.tld() + " go to the fletch DNS responder.\nnameserver 127.0.0.1\nport " + strconv.Itoa(d.port()) + "\n"
		return d.write(d.ResolverFile(), content)
	}
	return d.writeHosts(sites)
}

// Teardown undoes Setup: it removes the resolver file or the hosts-file
// block.
func (d DNSSetup) Teardown() (DNSChange, error) {
	if d.UsesResolver() {
		path := d.ResolverFile()
		ch := DNSChange{Path: path, Removed: true, DryRun: d.DryRun}
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			return ch, nil
		}
		ch.Changed = true
		if d.DryRun {
			return ch, nil
		}
		return ch, d.rootErr(os.Remove(path), path)
	}
	return d.writeHosts(nil)
}

func (d DNSSetup) write(path, content string) (DNSChange, error) {
	ch := DNSChange{Path: path, Content: content, DryRun: d.DryRun}
	if old, err := os.ReadFile(path); err == nil && string(old) == content {
		return ch, nil
	}
	ch.Changed = true
	if d.DryRun {
		return ch, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return ch, d.rootErr(err, path)
	}
	return ch, d.rootErr(os.WriteFile(path, []byte(content), 0o644), path)
}

// writeHosts replaces the fenced block of the hosts file with the sites'
// lines, or removes it when there are none. Lines outside the fences are
// kept as they are.
func (d DNSSetup) writeHosts(sites []Site) (DNSChange, error) {
	path := d.Hosts()
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return DNSChange{Path: path}, err
	}
	nl := "\n"
	if bytes.Contains(old, []byte("\r\n")) {
		nl = "\r\n"
	}
	var block []string
	if len(sites) > 0 {
		block = append(block, hostsBegin)
		for _, s := range sites {
			names := s.Host + " " + DashboardPrefix + s.Host
			block = append(block, "127.0.0.1 "+names, "::1 "+names)
		}
		block = append(block, hostsEnd)
	}
	content, err := replaceBlock(string(old), block, nl)
	if err != nil {
		return DNSChange{Path: path}, fmt.Errorf("devtls: %s: %w", path, err)
	}
	return d.write(path, content)
}

// replaceBlock swaps the fenced block of text for block, appending it when
// there is none.
func replaceBlock(text string, block []string, nl string) (string, error) {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	begin, end := -1, -1
	for i, l := range lines {
		switch strings.TrimSpace(l) {
		case hostsBegin:
			begin = i
		case hostsEnd:
			if begin >= 0 && end < 0 {
				end = i
			}
		}
	}
	if begin >= 0 && end < 0 {
		return "", errors.New(hostsBegin + " without " + hostsEnd + "; fix the file by hand")
	}
	if begin >= 0 {
		lines = append(lines[:begin:begin], append(block, lines[end+1:]...)...)
	} else if len(block) > 0 {
		for len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		lines = append(lines, block...)
		lines = append(lines, "")
	}
	return strings.Join(lines, nl), nil
}

func (d DNSSetup) rootErr(err error, path string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, fs.ErrPermission) {
		cmd := d.SudoCommand
		if cmd == "" {
			cmd = "fletch dns setup"
		}
		return fmt.Errorf("%w to write %s; run: sudo %s", ErrNeedsRoot, path, cmd)
	}
	return err
}

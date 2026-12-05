package cli

import (
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ColorEnabled reports whether w should get ANSI styling: never when
// NO_COLOR is set to anything; always when CLICOLOR_FORCE is set to
// anything but "0" (a parent process that pipes a child's output into its
// own terminal sets it); otherwise only when w is a terminal and TERM is
// not "dumb".
func ColorEnabled(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	if v := os.Getenv("CLICOLOR_FORCE"); v != "" && v != "0" {
		return true
	}
	return IsTerminal(w) && os.Getenv("TERM") != "dumb"
}

// IsTerminal reports whether w is a character device, such as a terminal.
func IsTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// Style applies ANSI styling when it is on, and returns text unchanged
// when it is off. The zero Style is off.
type Style struct{ On bool }

// StyleFor returns the Style for w (see ColorEnabled).
func StyleFor(w io.Writer) Style { return Style{On: ColorEnabled(w)} }

func (s Style) wrap(code, text string) string {
	if !s.On || text == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

// Bold makes text bold.
func (s Style) Bold(text string) string { return s.wrap("1", text) }

// Dim makes text dim.
func (s Style) Dim(text string) string { return s.wrap("2", text) }

// Red colors text red.
func (s Style) Red(text string) string { return s.wrap("31", text) }

// Green colors text green.
func (s Style) Green(text string) string { return s.wrap("32", text) }

// Yellow colors text yellow.
func (s Style) Yellow(text string) string { return s.wrap("33", text) }

// Magenta colors text magenta.
func (s Style) Magenta(text string) string { return s.wrap("35", text) }

// Cyan colors text cyan.
func (s Style) Cyan(text string) string { return s.wrap("36", text) }

// Status colors an HTTP status code: 2xx green, 3xx cyan, 4xx yellow, 5xx
// red.
func (s Style) Status(code int) string {
	text := strconv.Itoa(code)
	switch {
	case code >= 500:
		return s.Red(text)
	case code >= 400:
		return s.Yellow(text)
	case code >= 300:
		return s.Cyan(text)
	case code >= 200:
		return s.Green(text)
	}
	return text
}

var ansiRE = regexp.MustCompile("\x1b\\[[0-9;]*[A-Za-z]")

// StripANSI removes ANSI escape sequences from s.
func StripANSI(s string) string { return ansiRE.ReplaceAllString(s, "") }

// VisibleWidth is the number of runes of s outside ANSI escapes.
func VisibleWidth(s string) int { return utf8.RuneCountInString(StripANSI(s)) }

// Table writes rows as columns two spaces apart, padded by visible width
// so cells that carry ANSI styling still line up. The last column is not
// padded. A non-nil header is written first, in bold.
func Table(w io.Writer, st Style, indent string, header []string, rows [][]string) {
	all := rows
	if header != nil {
		all = append([][]string{header}, rows...)
	}
	var widths []int
	for _, r := range all {
		for i, c := range r {
			if i >= len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], VisibleWidth(c))
		}
	}
	for n, r := range all {
		var b strings.Builder
		b.WriteString(indent)
		for i, c := range r {
			if n == 0 && header != nil {
				c = st.Bold(c)
			}
			b.WriteString(c)
			if i < len(r)-1 {
				b.WriteString(strings.Repeat(" ", widths[i]-VisibleWidth(c)+2))
			}
		}
		fmt.Fprintln(w, strings.TrimRight(b.String(), " "))
	}
}

// LocalURL turns a listen address such as ":8080", "0.0.0.0:8080", or
// "127.0.0.1:8080" into a URL a browser can open from this machine:
// http://localhost:8080. A specific non-loopback host is kept. wildcard
// reports an address that listens on every interface, which other
// machines can reach too (see NetworkURL).
func LocalURL(addr string) (url string, wildcard bool) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		host, port = addr, ""
	}
	switch {
	case host == "" || host == "0.0.0.0" || host == "::":
		host, wildcard = "localhost", true
	case host == "localhost":
	case net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback():
		host = "localhost"
	}
	if port == "" {
		return "http://" + bracket(host), wildcard
	}
	return "http://" + net.JoinHostPort(host, port), wildcard
}

func bracket(host string) string {
	if strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}

// NetworkURL is the URL of addr on this machine's first non-loopback IPv4
// address, or "" when it has none. ifaceAddrs is net.InterfaceAddrs in
// production.
func NetworkURL(addr string, ifaceAddrs func() ([]net.Addr, error)) string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil || ifaceAddrs == nil {
		return ""
	}
	addrs, err := ifaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip4 := ip.To4(); ip4 != nil && !ip4.IsLoopback() && !ip4.IsLinkLocalUnicast() {
			return "http://" + net.JoinHostPort(ip4.String(), port)
		}
	}
	return ""
}

// listenSearch is how many ports after a busy one ListenFree tries before
// it lets the OS pick one.
const listenSearch = 20

// ListenFree listens on TCP addr, or on the next free port after it, or on
// any free port of its host, so a busy port never stops a dev server.
func ListenFree(addr string) (net.Listener, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, _ := strconv.Atoi(portStr)
	if port > 0 {
		for p := port; p < port+listenSearch && p <= 65535; p++ {
			if ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(p))); err == nil {
				return ln, nil
			}
		}
	}
	return net.Listen("tcp", net.JoinHostPort(host, "0"))
}

package admin

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/crest"
)

// Brand is the identity a panel shows: the app's, never Fletch's.
type Brand struct {
	Name string
	// Logo renders in the sidebar header; LogoURL is the alternative.
	Logo    crest.Component
	LogoURL string
	Favicon string
	// HomeURL is where the brand links; default the panel's dashboard.
	HomeURL string
}

// ThemeMode is the default color scheme. Users can switch; their choice is
// kept in localStorage under admin.<panel id>.theme.
type ThemeMode string

// The color schemes a panel can default to.
const (
	ThemeSystem ThemeMode = "system"
	ThemeLight  ThemeMode = "light"
	ThemeDark   ThemeMode = "dark"
)

// Density sets row and control heights.
type Density string

// The row and control densities.
const (
	Comfortable Density = "comfortable"
	Compact     Density = "compact"
)

// Theme overrides the panel's design tokens. Everything is written to a
// hashed theme.css, so pages carry no inline style attribute.
type Theme struct {
	// Accent and AccentDark (#rgb or #rrggbb) set --admin-accent in light
	// and dark mode; the on-accent text color is derived from each.
	Accent, AccentDark string
	Mode               ThemeMode
	// Tokens overrides any --admin-* custom property.
	Tokens map[string]string
	// Stylesheets are extra same-origin stylesheets loaded after admin.css.
	Stylesheets []string
	Density     Density
}

var (
	tokenKeyRE   = regexp.MustCompile(`^--admin-[a-z0-9-]+$`)
	tokenValueRE = regexp.MustCompile(`^[A-Za-z0-9#%.,()/+*" '\-]+$`)
	hexColorRE   = regexp.MustCompile(`^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$`)
)

func validTokenValue(v string) bool {
	l := strings.ToLower(v)
	return tokenValueRE.MatchString(v) && !strings.Contains(l, "url(") && !strings.Contains(l, "expression(") &&
		!strings.Contains(v, "/*") && !strings.Contains(v, "*/") && strings.Count(v, "(") == strings.Count(v, ")")
}

func (t Theme) validate() error {
	var errs []error
	for _, c := range []string{t.Accent, t.AccentDark} {
		if c != "" && !hexColorRE.MatchString(c) {
			errs = append(errs, fmt.Errorf("theme accent %q must be #rgb or #rrggbb", c))
		}
	}
	switch t.Mode {
	case "", ThemeSystem, ThemeLight, ThemeDark:
	default:
		errs = append(errs, fmt.Errorf("theme mode %q is not system, light, or dark", t.Mode))
	}
	switch t.Density {
	case "", Comfortable, Compact:
	default:
		errs = append(errs, fmt.Errorf("theme density %q is not comfortable or compact", t.Density))
	}
	for k, v := range t.Tokens {
		if !tokenKeyRE.MatchString(k) {
			errs = append(errs, fmt.Errorf("theme token %q must match --admin-[a-z0-9-]+", k))
		}
		if !validTokenValue(v) {
			errs = append(errs, fmt.Errorf("theme token %s has an unsafe value", k))
		}
	}
	for _, s := range t.Stylesheets {
		if !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || strings.ContainsAny(s, "\"'<> \\") {
			errs = append(errs, fmt.Errorf("theme stylesheet %q must be a same-origin path", s))
		}
	}
	return errors.Join(errs...)
}

// css returns the generated theme.css.
func (t Theme) css() string {
	var b strings.Builder
	decl := map[string]string{}
	light, dark := t.Accent, t.AccentDark
	if dark == "" {
		dark = light
	}
	if light == "" && dark != "" {
		light = dark
	}
	if light != "" {
		decl["--admin-accent"] = "light-dark(" + light + ", " + dark + ")"
		decl["--admin-on-accent"] = "light-dark(" + onColor(light) + ", " + onColor(dark) + ")"
	}
	for k, v := range t.Tokens {
		decl[k] = v
	}
	keys := make([]string, 0, len(decl))
	for k := range decl {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	b.WriteString(":root{")
	for _, k := range keys {
		b.WriteString(k + ":" + decl[k] + ";")
	}
	b.WriteString("}\n")
	return b.String()
}

func channel(hex string) float64 {
	n, _ := strconv.ParseUint(hex, 16, 8)
	c := float64(n) / 255
	if c <= 0.03928 {
		return c / 12.92
	}
	return math.Pow((c+0.055)/1.055, 2.4)
}

func luminance(color string) float64 {
	h := strings.TrimPrefix(color, "#")
	if len(h) == 3 {
		h = string([]byte{h[0], h[0], h[1], h[1], h[2], h[2]})
	}
	return 0.2126*channel(h[0:2]) + 0.7152*channel(h[2:4]) + 0.0722*channel(h[4:6])
}

// onColor picks white or near-black text, whichever contrasts more with c.
func onColor(c string) string {
	l := luminance(c)
	white := 1.05 / (l + 0.05)
	ink := (l + 0.05) / (luminance("#09090b") + 0.05)
	if white >= ink {
		return "#ffffff"
	}
	return "#09090b"
}

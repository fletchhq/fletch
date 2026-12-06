package ax

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
)

// RouteInfo is one registered route.
type RouteInfo struct {
	Method string `json:"method"`
	// Host is the Host group pattern, empty for a host-agnostic route.
	Host       string `json:"host,omitempty"`
	Pattern    string `json:"pattern"`
	Name       string `json:"name,omitempty"`
	InputType  string `json:"input_type,omitempty"`
	OutputType string `json:"output_type,omitempty"`
}

// ComponentInfo is one registered Live or static component.
type ComponentInfo struct {
	Name    string `json:"name"`
	Package string `json:"package"`
	Kind    string `json:"kind,omitempty"`
	File    string `json:"file,omitempty"`
	// Path is where a Live page is mounted.
	Path string `json:"path,omitempty"`
	// Endpoint is where a static frontend's shell of the page joins.
	Endpoint string `json:"endpoint,omitempty"`
}

// Registry collects what an app knows about itself and renders it as
// deterministic JSON: the same registrations in any order give the same bytes.
// It is safe for concurrent use.
type Registry struct {
	mu         sync.RWMutex
	version    string
	routes     map[string]RouteInfo
	components map[string]ComponentInfo
	subsystems map[string]SubsystemInfo
	elements   map[string]ElementInspect
	commands   map[string]CommandInspect
	assets     *AssetsInspect
	images     *ImagesInspect
	config     *ConfigInspect
	admin      []AdminPanelInspect
}

// NewRegistry returns an empty Registry reporting the given Fletch version.
func NewRegistry(fletchVersion string) *Registry {
	return &Registry{
		version:    fletchVersion,
		routes:     map[string]RouteInfo{},
		components: map[string]ComponentInfo{},
		subsystems: map[string]SubsystemInfo{},
		elements:   map[string]ElementInspect{},
		commands:   map[string]CommandInspect{},
	}
}

// AddRoute registers a route. Registering the same host, method, and pattern
// again replaces the earlier entry.
func (r *Registry) AddRoute(info RouteInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes[routeKey(info.Host, info.Method, info.Pattern)] = info
}

// AddComponent registers a component, replacing one of the same name.
func (r *Registry) AddComponent(info ComponentInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.components[info.Name] = info
}

// SetSubsystem records a provider under a subsystem name such as "storage".
func (r *Registry) SetSubsystem(name string, info SubsystemInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.subsystems[name] = cloneSubsystem(info)
}

// AddElement registers a Crest element, replacing one with the same tag.
func (r *Registry) AddElement(e ElementInspect) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.elements[e.Tag] = cloneElement(e)
}

// SetAssets records the asset section.
func (r *Registry) SetAssets(a AssetsInspect) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a.Transformers = slices.Clone(a.Transformers)
	a.Precompress = slices.Clone(a.Precompress)
	r.assets = &a
}

// SetImages records the images section.
func (r *Registry) SetImages(i ImagesInspect) {
	r.mu.Lock()
	defer r.mu.Unlock()
	i.Formats = slices.Clone(i.Formats)
	i.Sources = slices.Clone(i.Sources)
	i.Presets = slices.Clone(i.Presets)
	r.images = &i
}

// SetConfig records the config section. Secret entries are masked again
// here, so a caller's mistake cannot put a value into AX output.
func (r *Registry) SetConfig(c ConfigInspect) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c.LoadedFiles = slices.Clone(c.LoadedFiles)
	c.Entries = slices.Clone(c.Entries)
	if c.LoadedFiles == nil {
		c.LoadedFiles = []string{}
	}
	if c.Entries == nil {
		c.Entries = []ConfigEntry{}
	}
	for i := range c.Entries {
		if c.Entries[i].Secret && c.Entries[i].Value != "" {
			c.Entries[i].Value = "[REDACTED]"
		}
	}
	r.config = &c
}

// Routes lists routes ordered by pattern, then method, then host.
func (r *Registry) Routes() []RouteInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := slices.Collect(maps.Values(r.routes))
	slices.SortFunc(out, func(a, b RouteInfo) int {
		if c := strings.Compare(a.Pattern, b.Pattern); c != 0 {
			return c
		}
		if c := strings.Compare(a.Method, b.Method); c != 0 {
			return c
		}
		return strings.Compare(a.Host, b.Host)
	})
	return out
}

// Route finds a host-agnostic route by method and pattern.
func (r *Registry) Route(method, pattern string) (RouteInfo, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	info, ok := r.routes[routeKey("", method, pattern)]
	return info, ok
}

// RouteByName finds a named route.
func (r *Registry) RouteByName(name string) (RouteInfo, bool) {
	for _, info := range r.Routes() {
		if info.Name != "" && info.Name == name {
			return info, true
		}
	}
	return RouteInfo{}, false
}

// Components lists components ordered by name.
func (r *Registry) Components() []ComponentInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := slices.Collect(maps.Values(r.components))
	slices.SortFunc(out, func(a, b ComponentInfo) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Component finds a component by name.
func (r *Registry) Component(name string) (ComponentInfo, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	info, ok := r.components[name]
	return info, ok
}

// Subsystem finds a subsystem by name.
func (r *Registry) Subsystem(name string) (SubsystemInfo, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	info, ok := r.subsystems[name]
	return cloneSubsystem(info), ok
}

// Elements lists registered elements ordered by tag.
func (r *Registry) Elements() []ElementInspect {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ElementInspect, 0, len(r.elements))
	for _, e := range r.elements {
		out = append(out, cloneElement(e))
	}
	slices.SortFunc(out, func(a, b ElementInspect) int { return strings.Compare(a.Tag, b.Tag) })
	return out
}

// Element finds an element by tag.
func (r *Registry) Element(tag string) (ElementInspect, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.elements[tag]
	return cloneElement(e), ok
}

// AddCommand registers a command. Registering the same name again replaces
// the earlier entry.
func (r *Registry) AddCommand(c CommandInspect) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commands[c.Name] = cloneCommand(c)
}

// Commands lists registered commands, built-in ones first, each group
// ordered by name.
func (r *Registry) Commands() []CommandInspect {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]CommandInspect, 0, len(r.commands))
	for _, c := range r.commands {
		out = append(out, cloneCommand(c))
	}
	slices.SortFunc(out, func(a, b CommandInspect) int {
		if a.BuiltIn != b.BuiltIn {
			if a.BuiltIn {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

func cloneCommand(c CommandInspect) CommandInspect {
	c.Flags = slices.Clone(c.Flags)
	if c.Flags == nil {
		c.Flags = []FlagInspect{}
	}
	return c
}

// Report assembles the inspect document.
func (r *Registry) Report() InspectReport {
	r.mu.RLock()
	rep := InspectReport{
		Fletch:     r.version,
		Subsystems: make(map[string]SubsystemInfo, len(r.subsystems)),
		Assets:     r.assets,
		Images:     r.images,
		Config:     r.config,
	}
	for _, p := range r.admin {
		rep.Admin = append(rep.Admin, cloneAdminPanel(p))
	}
	for name, info := range r.subsystems {
		rep.Subsystems[name] = cloneSubsystem(info)
	}
	r.mu.RUnlock()
	rep.Elements = r.Elements()
	if cmds := r.Commands(); len(cmds) > 0 {
		rep.Commands = cmds
	}
	return rep
}

// InspectJSON renders Report as indented JSON with a trailing newline.
func (r *Registry) InspectJSON() ([]byte, error) { return marshal(r.Report()) }

// RoutesJSON renders Routes as indented JSON.
func (r *Registry) RoutesJSON() ([]byte, error) { return marshal(r.Routes()) }

// ComponentsJSON renders Components as indented JSON.
func (r *Registry) ComponentsJSON() ([]byte, error) { return marshal(r.Components()) }

func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func routeKey(host, method, pattern string) string {
	if host == "" {
		return method + " " + pattern
	}
	return host + " " + method + " " + pattern
}

func cloneSubsystem(s SubsystemInfo) SubsystemInfo {
	s.Settings = maps.Clone(s.Settings)
	if s.Disks != nil {
		disks := make([]DiskInspect, len(s.Disks))
		for i, d := range s.Disks {
			d.Settings = maps.Clone(d.Settings)
			d.Capabilities = slices.Clone(d.Capabilities)
			disks[i] = d
		}
		s.Disks = disks
	}
	return s
}

func cloneElement(e ElementInspect) ElementInspect {
	attrs := make([]AttrInspect, len(e.Attrs))
	for i, a := range e.Attrs {
		a.Enum = slices.Clone(a.Enum)
		attrs[i] = a
	}
	e.Attrs = attrs
	return e
}

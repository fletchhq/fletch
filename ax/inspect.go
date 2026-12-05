package ax

// InspectReport is the document `fletch ax inspect --json` returns.
type InspectReport struct {
	Fletch     string                   `json:"fletch"`
	Subsystems map[string]SubsystemInfo `json:"subsystems"`
	Assets     *AssetsInspect           `json:"assets,omitempty"`
	Images     *ImagesInspect           `json:"images,omitempty"`
	Elements   []ElementInspect         `json:"elements"`
	Commands   []CommandInspect         `json:"commands,omitempty"`
	Config     *ConfigInspect           `json:"config,omitempty"`
	// Routes, Live, Jobs, PubSub, and Storage are set by App.Inspect and
	// the overview of --fletch-inspect; Registry.Report leaves them out.
	Routes  []RouteInfo     `json:"routes,omitempty"`
	Live    []ComponentInfo `json:"live,omitempty"`
	Jobs    *JobsInspect    `json:"jobs,omitempty"`
	PubSub  *PubSubInspect  `json:"pubsub,omitempty"`
	Storage *StorageInspect `json:"storage,omitempty"`
	// Admin lists the admin panels mounted with fletch.MountAdmin.
	Admin []AdminPanelInspect `json:"admin,omitempty"`
	// Hosts is set when the app has Host groups, forwarded-header trust,
	// or an ask endpoint.
	Hosts *HostsInspect `json:"hosts,omitempty"`
	// DBConnections lists the app's primary database and read replica.
	DBConnections []DBConnection `json:"db_connections,omitempty"`
}

// DBConnection is one database the app holds open.
type DBConnection struct {
	// Role is "primary" or "replica".
	Role   string `json:"role"`
	Driver string `json:"driver"`
	// DSN is the connection string with its password redacted, when the
	// database handle exposes one.
	DSN  string       `json:"dsn,omitempty"`
	Pool *DBPoolStats `json:"pool,omitempty"`
}

// DBPoolStats is a database/sql pool's DBStats.
type DBPoolStats struct {
	MaxOpen        int   `json:"max_open"`
	Open           int   `json:"open"`
	InUse          int   `json:"in_use"`
	Idle           int   `json:"idle"`
	WaitCount      int64 `json:"wait_count"`
	WaitDurationMS int64 `json:"wait_duration_ms"`
}

// HostsInspect is the hosts section: the Host groups in precedence order,
// whether unmatched requests fall through to host-agnostic routes, the
// forwarded-header trust, and the on-demand TLS ask endpoint.
type HostsInspect struct {
	Enabled     bool               `json:"enabled"`
	Fallthrough bool               `json:"fallthrough"`
	Groups      []HostGroupInspect `json:"groups"`
	Forwarded   ForwardedInspect   `json:"forwarded"`
	Ask         AskInspect         `json:"ask"`
}

// HostGroupInspect is one Host group. Kind is "exact", "param", or "any".
type HostGroupInspect struct {
	Pattern string `json:"pattern"`
	Kind    string `json:"kind"`
	Routes  int    `json:"routes"`
}

// ForwardedInspect is the router's WithForwarded configuration.
type ForwardedInspect struct {
	Enabled bool     `json:"enabled"`
	Proto   bool     `json:"proto"`
	Host    bool     `json:"host"`
	Trusted []string `json:"trusted"`
}

// AskInspect reports whether a route or mount serves the on-demand TLS ask
// path. Host is the Host group it sits in, empty when it is host-agnostic,
// which is what Caddy needs.
type AskInspect struct {
	Path         string `json:"path"`
	Registered   bool   `json:"registered"`
	Host         string `json:"host,omitempty"`
	HostAgnostic bool   `json:"host_agnostic"`
}

// JobsInspect is the jobs section: the queue provider, the job kinds with
// a handler, and the registered schedules.
type JobsInspect struct {
	Provider     string            `json:"provider"`
	Settings     map[string]string `json:"settings,omitempty"`
	Capabilities []string          `json:"capabilities"`
	Kinds        []string          `json:"kinds"`
	Schedules    []ScheduleInspect `json:"schedules"`
}

// ScheduleInspect is one registered schedule.
type ScheduleInspect struct {
	Name string `json:"name"`
	Spec string `json:"spec"`
	Kind string `json:"kind"`
}

// PubSubInspect is the pubsub section: the broker, its capabilities, and
// the topics, patterns, and consumer groups the app subscribes to.
type PubSubInspect struct {
	Provider     string            `json:"provider"`
	Settings     map[string]string `json:"settings,omitempty"`
	Capabilities []string          `json:"capabilities"`
	Topics       []string          `json:"topics"`
	Groups       []string          `json:"groups"`
}

// ConfigInspect is the app's redacted configuration report: the
// environment, the files that were read, and where each value came from.
// A secret entry never holds its value.
type ConfigInspect struct {
	Env         string        `json:"env"`
	LoadedFiles []string      `json:"loaded_files"`
	Entries     []ConfigEntry `json:"entries"`
}

// ConfigEntry is one leaf of the config struct.
type ConfigEntry struct {
	Path      string `json:"path"`
	EnvVar    string `json:"env_var,omitempty"`
	Value     string `json:"value"`
	Source    string `json:"source"`
	Secret    bool   `json:"secret"`
	Required  string `json:"required,omitempty"`
	IsDefault bool   `json:"is_default"`
}

// CommandInspect is one command of the app's command line: a built-in such
// as serve or migrate, or one the app adds.
type CommandInspect struct {
	Name    string        `json:"name"`
	Summary string        `json:"summary,omitempty"`
	Usage   string        `json:"usage"`
	Flags   []FlagInspect `json:"flags"`
	BuiltIn bool          `json:"builtin"`
	Hidden  bool          `json:"hidden,omitempty"`
}

// FlagInspect is one flag of a command.
type FlagInspect struct {
	Name    string `json:"name"`
	Usage   string `json:"usage,omitempty"`
	Default string `json:"default,omitempty"`
	Type    string `json:"type"`
}

// SubsystemInfo is one provider's redacted self-description.
type SubsystemInfo struct {
	Provider  string            `json:"provider"`
	Processor string            `json:"processor,omitempty"`
	Store     string            `json:"store,omitempty"`
	Settings  map[string]string `json:"settings,omitempty"`
	// Capabilities lists optional features the provider supports, such as
	// pub/sub consumer groups.
	Capabilities []string `json:"capabilities,omitempty"`
	// Topics and Groups list the pub/sub topics, patterns, and consumer
	// groups the app has subscribed to.
	Topics []string `json:"topics,omitempty"`
	Groups []string `json:"groups,omitempty"`
	// Default and Disks describe the named disks of the storage subsystem.
	Default string        `json:"default,omitempty"`
	Disks   []DiskInspect `json:"disks,omitempty"`
}

// DiskInspect is one named storage disk: its provider, the optional
// interfaces it implements, and its settings with secrets redacted. Error
// says why a configured disk could not be built.
type DiskInspect struct {
	Name         string            `json:"name"`
	Default      bool              `json:"default"`
	Provider     string            `json:"provider"`
	Capabilities []string          `json:"capabilities"`
	Settings     map[string]string `json:"settings,omitempty"`
	Error        string            `json:"error,omitempty"`
}

// StorageInspect is the storage section of `fletch ax inspect`. Source is
// "app" for an inspected app and "config" for the project's storage config
// files read without running it.
type StorageInspect struct {
	Source      string        `json:"source"`
	Default     string        `json:"default"`
	Disks       []DiskInspect `json:"disks"`
	ConfigFiles []string      `json:"config_files,omitempty"`
}

// AssetsInspect describes the active asset Resolver and Pipeline.
type AssetsInspect struct {
	Transformers []string        `json:"transformers,omitempty"`
	CDN          string          `json:"cdn"`
	Precompress  []string        `json:"precompress,omitempty"`
	SRI          string          `json:"sri,omitempty"`
	Manifest     ManifestInspect `json:"manifest"`
}

// ManifestInspect summarizes the last asset manifest.
type ManifestInspect struct {
	Entries int `json:"entries"`
	// Built is the RFC 3339 build time.
	Built string `json:"built,omitempty"`
}

// ImagesInspect describes the active image Service.
type ImagesInspect struct {
	Formats          []string        `json:"formats,omitempty"`
	Sources          []string        `json:"sources,omitempty"`
	SignedTransforms bool            `json:"signed_transforms"`
	MaxPixels        int             `json:"max_pixels,omitempty"`
	Presets          []PresetInspect `json:"presets,omitempty"`
}

// PresetInspect is one image preset.
type PresetInspect struct {
	Name        string   `json:"name"`
	Widths      []int    `json:"widths"`
	Aspect      string   `json:"aspect,omitempty"`
	Fit         string   `json:"fit,omitempty"`
	Formats     []string `json:"formats,omitempty"`
	Placeholder string   `json:"placeholder,omitempty"`
}

// ElementInspect is one registered Crest element and its typed attributes.
type ElementInspect struct {
	Tag         string        `json:"tag"`
	Prefix      bool          `json:"prefix,omitempty"` // Tag matches every tag that starts with it.
	Version     string        `json:"version,omitempty"`
	Source      string        `json:"source"`
	Mode        string        `json:"mode"`
	RawBody     bool          `json:"raw_body"`
	Description string        `json:"description,omitempty"`
	Attrs       []AttrInspect `json:"attrs"`
}

// AttrInspect is one attribute of an element.
type AttrInspect struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Required bool     `json:"required,omitempty"`
	Enum     []string `json:"enum,omitempty"`
	Default  string   `json:"default,omitempty"`
	Doc      string   `json:"doc,omitempty"`
}

// PropInfo is one exported field of a component's props struct.
type PropInfo struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Embedded bool   `json:"embedded,omitempty"`
	Tag      string `json:"tag,omitempty"`
	Doc      string `json:"doc,omitempty"`
}

// ComponentDetail is one component found in the source tree: its Go type,
// its Crest template, and, when asked for, its props.
type ComponentDetail struct {
	Name     string `json:"name"`
	Package  string `json:"package"`
	Kind     string `json:"kind"`
	File     string `json:"file"`
	Template string `json:"template,omitempty"`
	// AliasOf is the type a `type Name = pkg.Type` alias stands for.
	AliasOf string `json:"alias_of,omitempty"`
	// Props are the exported fields; nil when the caller did not ask for
	// them or the type lives outside the module.
	Props []PropInfo `json:"props,omitempty"`
}

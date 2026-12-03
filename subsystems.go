package fletch

import (
	"maps"
	"regexp"

	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/cache"
	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/storage"
)

// Each subsystem lives in its own module and has its own Description type;
// these turn them into the ax.SubsystemInfo of fletch ax inspect. Providers
// redact their own settings, and redactSettings is a second guard for
// providers that forget a secret.

const redacted = "[redacted]"

var secretName = regexp.MustCompile(`(?i)secret|passw|token|credential|api[_-]?key|private|signing|(^|[_-])key$`)

func redactSettings(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := maps.Clone(in)
	for k := range out {
		if secretName.MatchString(k) {
			out[k] = redacted
		}
	}
	return out
}

func info(provider string, settings map[string]string) ax.SubsystemInfo {
	return ax.SubsystemInfo{Provider: provider, Settings: redactSettings(settings)}
}

func describeStorage(s storage.Store) ax.SubsystemInfo {
	d := s.Describe()
	return info(d.Provider, d.Settings)
}

// describeStorageDisks reports the upload store plus every named disk. An
// app without a manager has one disk, "default".
func describeStorageDisks(upload storage.Store, m *storage.Manager) ax.SubsystemInfo {
	si := describeStorage(upload)
	if m == nil {
		m = storage.NewManager("default", upload)
	}
	dm := m.DescribeManager()
	si.Default = dm.Default
	si.Disks = make([]ax.DiskInspect, 0, len(dm.Disks))
	for _, d := range dm.Disks {
		si.Disks = append(si.Disks, ax.DiskInspect{
			Name: d.Name, Default: d.Default, Provider: d.Description.Provider,
			Capabilities: d.Capabilities, Settings: redactSettings(d.Description.Settings),
		})
	}
	return si
}

func describeCache(c cache.Cache) ax.SubsystemInfo {
	d := c.Describe()
	return info(d.Provider, d.Settings)
}

func describeQueue(q quiver.Queue) ax.SubsystemInfo {
	d := q.Describe()
	return info(d.Provider, d.Settings)
}

func describeSessions(s auth.SessionStore) ax.SubsystemInfo {
	d := s.Describe()
	return info(d.Provider, d.Settings)
}

func describeAuth(a auth.Authenticator) ax.SubsystemInfo {
	d := a.Describe()
	return info(d.Provider, d.Settings)
}

func describeBroker(b pubsub.Broker) ax.SubsystemInfo {
	d := b.Describe()
	si := info(d.Provider, d.Settings)
	si.Capabilities = pubsub.Capabilities(b)
	si.Topics, si.Groups = d.Topics, d.Groups
	return si
}

func describeMailer(m mail.Mailer) ax.SubsystemInfo {
	d := m.Describe()
	return info(d.Provider, d.Settings)
}

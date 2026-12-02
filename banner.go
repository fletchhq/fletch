package fletch

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/cli"
	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/quiver"
)

// banner is what the startup banner reports about one serve call.
type banner struct {
	dev  bool
	addr string
	// appURL replaces the URL of addr, as serve --https does; the network
	// URL is then left out, since the certificate does not name it.
	appURL  string
	dashURL string
	ready   time.Duration
}

// writeBanner prints the startup banner: version, mode, start time, the
// URLs to open, and a summary of the app's subsystems. It is styled only
// on a color terminal. ifaceAddrs finds the network URL of an address that
// listens on every interface.
func (a *App) writeBanner(w io.Writer, b banner, ifaceAddrs func() ([]net.Addr, error)) {
	st := cli.StyleFor(w)
	mode := "prod"
	if b.dev {
		mode = "dev"
	}
	arrow := "-"
	if st.On {
		arrow = "➜"
	}
	fmt.Fprintf(w, "\n  %s %s  %s  %s  %s\n\n",
		st.Bold(st.Magenta("fletch")), Version, st.Bold(programName()), st.Cyan(mode),
		st.Dim("ready in "+strconv.FormatInt(b.ready.Milliseconds(), 10)+" ms"))

	url := func(label, u string) {
		fmt.Fprintf(w, "  %s %s %s\n", st.Green(arrow), st.Bold(fmt.Sprintf("%-11s", label)), st.Cyan(u))
	}
	appURL, wildcard := cli.LocalURL(b.addr)
	if b.appURL != "" {
		appURL, wildcard = b.appURL, false
	}
	url("App:", appURL)
	if wildcard {
		if n := cli.NetworkURL(b.addr, ifaceAddrs); n != "" {
			url("Network:", n)
		}
	}
	if b.dashURL != "" {
		url("Dashboard:", b.dashURL)
	}
	fmt.Fprintln(w)
	rows := a.subsystemSummary()
	for i := range rows {
		rows[i][0] = st.Dim(rows[i][0])
	}
	cli.Table(w, st, "  ", nil, rows)
	fmt.Fprintln(w)
}

// subsystemSummary is the banner's subsystem rows: routes, database, jobs,
// mail, Live, and assets.
func (a *App) subsystemSummary() [][]string {
	routes, live := a.routeCounts()
	q := a.describeQueue()
	jobs := []string{q.Provider}
	if in, ok := a.queue.(quiver.Inspector); ok {
		jobs = append(jobs, plural(len(in.Kinds()), "handler"), plural(len(in.Schedules()), "schedule"))
	}
	if q.Settings["workers_enabled"] == "true" {
		jobs = append(jobs, "workers on")
	} else {
		jobs = append(jobs, "workers off")
	}
	mailer := []string{a.mailer.Describe().Provider}
	if _, ok := a.mailer.(*mail.OutboxMailer); ok {
		mailer = append(mailer, "dev inbox (nothing is delivered)")
	}
	return [][]string{
		{"routes", strconv.Itoa(routes)},
		{"database", dbDriver(a)},
		{"jobs", strings.Join(jobs, " · ")},
		{"mail", strings.Join(mailer, " · ")},
		{"live", plural(live, "page") + " · " + a.pubsub.Describe().Provider},
		{"assets", a.assets.Describe().Provider},
	}
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}

// routeCounts counts the routes, without mounts, and the Live pages among
// them.
func (a *App) routeCounts() (routes, live int) {
	for _, r := range a.router.RouteTable() {
		if r.Kind == "mount" {
			continue
		}
		routes++
		if r.Kind == "live" && r.Method == http.MethodGet {
			live++
		}
	}
	return routes, live
}

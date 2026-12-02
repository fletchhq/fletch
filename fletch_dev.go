//go:build fletchdev

package fletch

func init() {
	devLive = &liveSessions{}
	devAX = mountDevAX
}

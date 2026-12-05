package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fletchhq/fletch/assets/pipeline"
	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/cli"
	"github.com/fletchhq/fletch/devtls"
)

// devSignals end fletch dev: Ctrl-C and a plain kill both stop the app
// child and the proxy instead of orphaning the child.
var devSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}

func devCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := newFlags("dev", stderr)
	addr := fl.String("addr", "127.0.0.1:3000", "address the dev proxy listens on")
	poll := fl.Duration("poll", 100*time.Millisecond, "how often to look for changed files")
	dashAddr := fl.String("dashboard-addr", "", "loopback address of the dev dashboard (default 127.0.0.1 on the --addr port + 1000; the next free port when busy)")
	noDash := fl.Bool("no-dashboard", false, "do not serve the dev dashboard")
	useHTTPS := fl.Bool("https", false, "serve the dev proxy over HTTPS at https://<app>.localhost:<port> with a certificate from the local CA (trust it once with fletch tls trust)")
	tidy := fl.Bool("tidy", false, "run fletch mod sync (local Fletch replaces, go mod tidy) before the first build")
	storeFlag := fl.String("store-dir", "", "directory of the local CA with --https (default $FLETCH_TLS_DIR, else ~/.fletch)")
	if err := fl.Parse(args); err != nil || fl.NArg() > 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if src, _, err := detectApp(); err != nil {
		fmt.Fprintln(stderr, "fletch dev:", err)
		return 1
	} else if src == noApp {
		fmt.Fprintln(stderr, "fletch dev: run it in the app root, next to a go.mod that requires github.com/fletchhq/fletch, with a main package in the root or under ./cmd")
		return 1
	}
	started := time.Now()
	ctx, stop := signal.NotifyContext(ctx, devSignals...)
	defer stop()
	if *tidy {
		if err := devTidy(ctx, stderr); err != nil {
			fmt.Fprintln(stderr, "fletch dev --tidy:", err)
			return 1
		}
	}

	assets := selectAssetPipelineAt(appAssets(ctx, stderr), assetSourceRoot(), pipeline.ViteDevLog(stderr))
	stopAssets, err := startAssets(ctx, assets)
	if err != nil {
		fmt.Fprintln(stderr, "fletch dev:", err)
		return 1
	}
	defer stopAssets()
	b := newDevBuilder(stderr)
	s := newDevServer(stderr, b.build, assets)
	s.textSwap = b.swapText

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		fmt.Fprintln(stderr, "fletch dev:", err)
		return 1
	}
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	var networkURL string
	var devStore *devtls.Store
	if *useHTTPS {
		var httpsURL string
		var err error
		devStore, httpsURL, err = devHTTPSListener(&ln, *storeFlag)
		if err != nil {
			ln.Close()
			fmt.Fprintln(stderr, "fletch dev --https:", err)
			return 1
		}
		s.publicURL = httpsURL
	} else {
		s.publicURL, networkURL = devURLs(ln.Addr().String(), net.InterfaceAddrs)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	s.color = cli.ColorEnabled(stderr)
	if !*noDash {
		addr, err := devDashboardAddr(*dashAddr, ln.Addr())
		if err != nil {
			fmt.Fprintln(stderr, "fletch dev:", err)
			return 2
		}
		dln, err := cli.ListenFree(addr)
		if err != nil {
			fmt.Fprintln(stderr, "fletch dev: dashboard:", err)
			return 1
		}
		dsrv := &http.Server{Handler: s.dashboardHandler(), ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = dsrv.Serve(dln) }()
		defer dsrv.Close()
		s.dashURL, _ = cli.LocalURL(dln.Addr().String())
	}

	closeAX, err := s.listenAX(".", s.publicURL)
	if err != nil {
		fmt.Fprintln(stderr, "fletch dev: runtime AX endpoint:", err)
		return 1
	}
	defer closeAX()

	w := newWatcher(".")
	if _, vite := assets.(*pipeline.VitePipeline); assets != nil && !vite {
		if css := stylesheets(); len(css) > 0 {
			s.assetsChanged(ctx, css, notifyNone)
		}
	}
	s.rebuild(ctx)
	s.mu.Lock()
	buildOK := s.cur != nil
	s.mu.Unlock()
	sum, _ := s.readAppSummary(ctx, 2*time.Second)
	writeDevBanner(stdout, s.publicURL, networkURL, s.dashURL, time.Since(started), sum, buildOK)
	if devStore != nil {
		if ts, err := newTruster(devStore, false).Status(ctx); err == nil && !ts.Trusted {
			fmt.Fprintf(stdout, "  %s\n\n", cli.StyleFor(stdout).Yellow("The Fletch CA is not trusted yet: run fletch tls trust, then restart your browser."))
		}
	}
	s.watch(ctx, w, *poll)
	s.shutdown()
	return 0
}

// devTidy is fletch mod sync for the app in the working directory, with its
// summary on stderr.
func devTidy(ctx context.Context, stderr io.Writer) error {
	res, err := modSync(ctx, ".", false)
	if err != nil {
		return err
	}
	printModSync(stderr, res)
	if res.Tidy == "failed" {
		return errors.New("go mod tidy failed")
	}
	return nil
}

// devHTTPSListener wraps *ln in TLS with a leaf for <app>.localhost,
// *.<app>.localhost, localhost, and the loopback addresses from the local CA store, and
// returns the store and the app's HTTPS URL. The leaf is minted on first
// use. The dashboard stays on plain loopback HTTP.
func devHTTPSListener(ln *net.Listener, storeFlag string) (*devtls.Store, string, error) {
	dir, err := localStoreDir(storeFlag)
	if err != nil {
		return nil, "", err
	}
	store := devtls.NewStore(dir)
	host := cwdSiteName() + ".localhost"
	hosts := []string{host, "*." + host, "localhost", "127.0.0.1", "::1"}
	if _, err := store.MintCert(hosts...); err != nil {
		return nil, "", err
	}
	_, port, err := net.SplitHostPort((*ln).Addr().String())
	if err != nil {
		return nil, "", err
	}
	u := "https://" + host
	if port != "443" {
		u += ":" + port
	}
	*ln = tls.NewListener(*ln, store.TLSConfig(hosts...))
	return store, u, nil
}

// appAssets reports the app's assets subsystem from --fletch-inspect. An app
// that cannot be inspected yields the zero value, so dev falls back to the
// default pipeline.
func appAssets(ctx context.Context, stderr io.Writer) ax.SubsystemInfo {
	src, pkg, err := detectApp()
	if err != nil || !src.answersInspect() {
		return ax.SubsystemInfo{}
	}
	bin, err := ensureAppBinary(ctx, stderr, pkg)
	if err == nil {
		var subs map[string]ax.SubsystemInfo
		if err = runInspect(ctx, bin, "subsystems", &subs); err == nil {
			return subs["assets"]
		}
	}
	var buildFailed *goBuildFailure
	if errors.As(err, &buildFailed) {
		fmt.Fprintln(stderr, "fletch dev: the app does not build yet; using the default asset pipeline until it does")
		return ax.SubsystemInfo{}
	}
	fmt.Fprintf(stderr, "fletch dev: cannot read the app's asset provider, using the default pipeline: %v\n", err)
	return ax.SubsystemInfo{}
}

// startAssets starts the pipeline's dev process, such as the Vite dev
// server, when it has one. The returned func stops it.
func startAssets(ctx context.Context, p pipeline.Pipeline) (func(), error) {
	s, ok := p.(interface{ Start(context.Context) error })
	if !ok {
		return func() {}, nil
	}
	if err := s.Start(ctx); err != nil {
		return nil, err
	}
	return func() {
		if c, ok := p.(io.Closer); ok {
			c.Close()
		}
	}, nil
}

// selectAssetPipeline picks the dev asset pipeline: the Vite build half at
// the reported root and dev server when the app's resolver is Vite, else the
// default pipeline over assets/ when that directory exists. viteOpts apply
// to the Vite pipeline only.
func selectAssetPipeline(info ax.SubsystemInfo, hasAssetsDir bool, viteOpts ...pipeline.ViteOption) pipeline.Pipeline {
	root := ""
	if hasAssetsDir {
		root = "assets"
	}
	return selectAssetPipelineAt(info, root, viteOpts...)
}

// assetSourceRoot is the directory holding the app's asset sources:
// resources/ in the modular layout, assets/ in the older one, or "" when
// neither exists.
func assetSourceRoot() string {
	for _, d := range []string{"resources", "assets"} {
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			return d
		}
	}
	return ""
}

// selectAssetPipelineAt is selectAssetPipeline with the source directory
// named; "" means the app has none.
func selectAssetPipelineAt(info ax.SubsystemInfo, srcRoot string, viteOpts ...pipeline.ViteOption) pipeline.Pipeline {
	if info.Provider == "vite" {
		opts := slices.Clone(viteOpts)
		if ds := info.Settings["dev_server"]; ds != "" && ds != "[redacted]" {
			opts = append(opts, pipeline.ViteDevServer(ds))
		}
		if rt := info.Settings["runtime"]; rt != "" {
			opts = append(opts, pipeline.ViteRuntime(rt))
		}
		root := info.Settings["root"]
		if root == "" {
			root = "."
		}
		return pipeline.NewVite(root, opts...)
	}
	if srcRoot != "" {
		return pipeline.New(srcRoot)
	}
	return nil
}

// stylesheets lists the .css sources under resources/ and assets/, so the first build
// fetches and verifies Tailwind before any page asks for CSS.
func stylesheets() []string {
	var out []string
	for _, root := range []string{"resources", "assets"} {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(p, ".css") && !strings.HasPrefix(filepath.ToSlash(p), root+"/gen/") {
				out = append(out, filepath.ToSlash(p))
			}
			return nil
		})
	}
	return out
}

// watch polls for changes until ctx is done. A burst of saves is handled
// once: changes are collected until a poll finds nothing new.
func (s *devServer) watch(ctx context.Context, w *watcher, interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	var pending []string
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		changed := w.scan()
		for _, p := range changed {
			if !slices.Contains(pending, p) {
				pending = append(pending, p)
			}
		}
		if len(changed) > 0 || len(pending) == 0 {
			continue
		}
		s.logf("changed: %s", strings.Join(pending, ", "))
		s.changed(ctx, pending)
		pending = nil
	}
}

// listenAX serves the runtime AX endpoint on a local socket and records
// its address in .fletch/dev/ax.json for fletch mcp. The socket is a Unix
// domain socket, which Windows 10 and later support too; it is never a
// TCP port.
func (s *devServer) listenAX(root, proxyURL string) (func(), error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(abs))
	sock := filepath.Join(os.TempDir(), "fletch-dev-"+hex.EncodeToString(sum[:6])+".sock")
	os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{Handler: s.axHandler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	info := filepath.Join(root, devInfoFile)
	b, _ := json.Marshal(devInfo{Network: "unix", Address: sock, Proxy: proxyURL, PID: os.Getpid()})
	if err := os.MkdirAll(filepath.Dir(info), 0o755); err != nil {
		srv.Close()
		return nil, err
	}
	if err := os.WriteFile(info, b, 0o644); err != nil {
		srv.Close()
		return nil, err
	}
	return func() {
		srv.Close()
		os.Remove(info)
		os.Remove(sock)
	}, nil
}

// devBuilder is the real build: codegen, then go build into a fresh binary
// per build, since the previous one may still be running.
type devBuilder struct {
	log io.Writer
	n   int
}

func newDevBuilder(log io.Writer) *devBuilder { return &devBuilder{log: log} }

func (b *devBuilder) build(ctx context.Context) (launch, []ax.Diagnostic, error) {
	if err := genBinders([]string{"./..."}); err != nil {
		return launch{}, nil, fmt.Errorf("fletch gen (binders): %w", err)
	}
	if err := genJSONEncoders([]string{"./..."}); err != nil {
		return launch{}, nil, fmt.Errorf("fletch gen (JSON encoders): %w", err)
	}
	var out, errOut bytes.Buffer
	code, err := runCompiler(ctx, []string{"compile", "--json", "./..."}, &out, &errOut, b.log)
	if err != nil {
		return launch{}, nil, err
	}
	var diags []ax.Diagnostic
	if jerr := json.Unmarshal(out.Bytes(), &diags); jerr != nil {
		return launch{}, nil, fmt.Errorf("fletch gen (templates, exit %d): %s", code, strings.TrimSpace(errOut.String()))
	}
	if hasError(diags) {
		return launch{}, diags, nil
	}
	if err := genModels(ctx, b.log, b.log); err != nil {
		return launch{}, nil, err
	}

	dir := filepath.Join(".fletch", "dev", "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return launch{}, nil, err
	}
	b.n++
	bin, err := filepath.Abs(filepath.Join(dir, exeName("app-"+strconv.Itoa(b.n))))
	if err != nil {
		return launch{}, nil, err
	}
	b.prune(dir, bin)
	_, pkg, err := detectApp()
	if err != nil {
		return launch{}, nil, err
	}
	if pkg == "" {
		return launch{}, nil, errors.New("no main package in the app root or under ./cmd")
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-tags", "fletchdev", "-o", bin, pkg)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	buildOut, err := cmd.CombinedOutput()
	if err == nil {
		return launch{path: bin}, diags, nil
	}
	goDiags, err := b.goBuildDiags(ctx, buildOut)
	if err != nil {
		return launch{}, nil, err
	}
	return launch{}, append(diags, goDiags...), nil
}

func hasError(diags []ax.Diagnostic) bool {
	return slices.ContainsFunc(diags, func(d ax.Diagnostic) bool { return d.Severity == ax.SeverityError })
}

// prune removes binaries of builds before the previous one; the previous
// one may still be serving.
func (b *devBuilder) prune(dir, keep string) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		name := strings.TrimSuffix(e.Name(), ".exe")
		n, err := strconv.Atoi(strings.TrimPrefix(name, "app-"))
		if err == nil && n < b.n-1 {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// goBuildDiags turns go build output into diagnostics. Errors in generated
// _crest.go files are re-derived with the Crest checker, which reports
// them at their .crest line and column.
func (b *devBuilder) goBuildDiags(ctx context.Context, out []byte) ([]ax.Diagnostic, error) {
	var diags []ax.Diagnostic
	var crestDirs []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		m := goErrRE.FindStringSubmatch(strings.TrimSpace(sc.Text()))
		if m == nil {
			continue
		}
		file := strings.TrimPrefix(filepath.ToSlash(m[1]), "./")
		if strings.HasSuffix(file, "_crest.go") {
			if d := filepath.Dir(filepath.FromSlash(file)); !slices.Contains(crestDirs, d) {
				crestDirs = append(crestDirs, d)
			}
			continue
		}
		line, _ := strconv.Atoi(m[2])
		col, _ := strconv.Atoi(m[3])
		diags = append(diags, diag("GO", ax.SeverityError, file, line, col, m[4], ""))
	}
	if len(crestDirs) > 0 {
		var cout, cerr bytes.Buffer
		if _, err := runCompiler(ctx, append([]string{"check", "--json"}, crestDirs...), &cout, &cerr, b.log); err != nil {
			return nil, err
		}
		var mapped []ax.Diagnostic
		if err := json.Unmarshal(cout.Bytes(), &mapped); err != nil {
			return nil, fmt.Errorf("crest check: %s", strings.TrimSpace(cerr.String()))
		}
		for i := range mapped {
			mapped[i].File = filepath.ToSlash(mapped[i].File)
		}
		diags = append(diags, mapped...)
	}
	hint := diagnoseGoBuildError(".", string(out))
	if hint != nil {
		var kept []ax.Diagnostic
		for _, x := range diags {
			if x.Code != "GO" {
				kept = append(kept, x)
			}
		}
		raw := diag("GO001", ax.SeverityError, "", 0, 0, "go build failed:\n"+strings.TrimSpace(string(out)), "fix the build error above; fletch dev retries on the next save")
		raw.Hint = hint.Text
		return append([]ax.Diagnostic{raw}, kept...), nil
	}
	if len(diags) == 0 {
		return []ax.Diagnostic{diag("GO001", ax.SeverityError, "", 0, 0, "go build failed:\n"+strings.TrimSpace(string(out)), "fix the build error above; fletch dev retries on the next save")}, nil
	}
	return diags, nil
}

// devAppName is the name the dev build reports as its program: the last
// element of the module path, else the directory, so the dashboard and
// banner show "app1" and not the build's file name "app-1".
func devAppName() string {
	if mod, err := modulePath(); err == nil && mod != "" {
		base := path.Base(mod)
		if len(base) > 1 && base[0] == 'v' && strings.Trim(base[1:], "0123456789") == "" && path.Dir(mod) != "." {
			base = path.Base(path.Dir(mod))
		}
		return base
	}
	if wd, err := os.Getwd(); err == nil {
		return filepath.Base(wd)
	}
	return ""
}

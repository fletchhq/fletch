// Command taskflow runs the TaskFlow reference app.
//
//	TASKFLOW_DEV=1 TASKFLOW_SEED=1 go run ./cmd/taskflow
//
// then open http://localhost:8080/dev/login/1. Without TASKFLOW_DEV there
// is no login page: sessions come from your own sign-in code.
//
// Settings: FLETCH_ADDR, PORT, or TASKFLOW_ADDR (first one set wins;
// default :8080), TASKFLOW_DB (default
// taskflow.db), TASKFLOW_SECRET (32 or more bytes; random when unset, which
// signs everyone out on restart), TASKFLOW_SMTP_HOST, TASKFLOW_SMTP_PORT,
// TASKFLOW_SMTP_USER, TASKFLOW_SMTP_PASSWORD, TASKFLOW_SEED, TASKFLOW_DEV.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/data"
	"github.com/fletchhq/fletch/data/sqlite"
	"github.com/fletchhq/fletch/examples/taskflow/app"
	taskdb "github.com/fletchhq/fletch/examples/taskflow/db"
	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/quiver/goqite"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		log.Fatal(err)
	}
}

// inspecting reports whether args ask for the --fletch-inspect report.
func inspecting(args []string) bool {
	for _, a := range args {
		if a == "--fletch-inspect" || strings.HasPrefix(a, "--fletch-inspect=") {
			return true
		}
	}
	return false
}

// listenAddr is where the server listens: FLETCH_ADDR (set by fletch dev),
// then PORT (a bare port gets a ":" prefix), then TASKFLOW_ADDR, then :8080.
func listenAddr(getenv func(string) string) string {
	if v := getenv("FLETCH_ADDR"); v != "" {
		return v
	}
	if v := getenv("PORT"); v != "" {
		if _, err := strconv.Atoi(v); err == nil {
			return ":" + v
		}
		return v
	}
	if v := getenv("TASKFLOW_ADDR"); v != "" {
		return v
	}
	return ":8080"
}

// inspect prints the app's inspect report. It builds the app on an in-memory
// database and queue, so it reads and writes no file and opens no socket.
func inspect(args []string, w io.Writer) error {
	db, err := sqlite.Open(":memory:")
	if err != nil {
		return err
	}
	defer db.Close()
	a, err := app.New(app.Deps{
		DB:       db.DB,
		Sessions: auth.MemorySessions(),
		Queue:    quiver.Memory(),
		PubSub:   pubsub.Memory(),
		Mailer:   mail.Outbox(),
		Secret:   []byte(rand.Text() + rand.Text()),
	})
	if err != nil {
		return err
	}
	a.HandleInspectFlag(args, w)
	return nil
}

func run(args []string, stdout io.Writer) error {
	if inspecting(args) {
		return inspect(args, stdout)
	}
	db, err := sqlite.Open(env("TASKFLOW_DB", "taskflow.db"))
	if err != nil {
		return err
	}
	defer db.Close()

	secret := []byte(os.Getenv("TASKFLOW_SECRET"))
	if len(secret) == 0 {
		secret = []byte(rand.Text() + rand.Text())
		log.Print("TASKFLOW_SECRET is not set: using a random one, so sessions end when the server stops")
	}
	var mailer mail.Mailer = mail.Outbox()
	if host := os.Getenv("TASKFLOW_SMTP_HOST"); host != "" {
		port, _ := strconv.Atoi(os.Getenv("TASKFLOW_SMTP_PORT"))
		mailer = mail.SMTP(mail.SMTPConfig{Host: host, Port: port, Username: os.Getenv("TASKFLOW_SMTP_USER"), Password: os.Getenv("TASKFLOW_SMTP_PASSWORD")})
	} else {
		log.Print("TASKFLOW_SMTP_HOST is not set: digests go to an in-memory outbox")
	}
	dev := os.Getenv("TASKFLOW_DEV") != ""
	queue := goqite.New(db.DB)

	a, err := app.New(app.Deps{
		DB:             db.DB,
		Sessions:       auth.DBSessions(db.DB),
		Queue:          queue,
		PubSub:         pubsub.Memory(),
		Mailer:         mailer,
		Secret:         secret,
		InsecureCookie: dev,
		DevLogin:       dev,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if _, err := data.MigrateDir(ctx, db.DB, taskdb.Migrations()); err != nil {
		return err
	}
	if os.Getenv("TASKFLOW_SEED") != "" {
		if err := app.Seed(ctx, db.DB); err != nil {
			return err
		}
	}

	go func() {
		if err := queue.Run(ctx); err != nil {
			log.Printf("queue stopped: %v", err)
		}
	}()
	srv := &http.Server{Addr: listenAddr(os.Getenv), Handler: a.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "taskflow listening on %s\n", ln.Addr())
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

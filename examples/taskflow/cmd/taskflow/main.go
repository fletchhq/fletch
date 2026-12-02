// Command taskflow runs the TaskFlow reference app.
//
//	TASKFLOW_DEV=1 TASKFLOW_SEED=1 go run ./cmd/taskflow
//
// then open http://localhost:8080/dev/login/1. Without TASKFLOW_DEV there
// is no login page: sessions come from your own sign-in code.
//
// Settings: TASKFLOW_ADDR (default :8080), TASKFLOW_DB (default
// taskflow.db), TASKFLOW_SECRET (32 or more bytes; random when unset, which
// signs everyone out on restart), TASKFLOW_SMTP_HOST, TASKFLOW_SMTP_PORT,
// TASKFLOW_SMTP_USER, TASKFLOW_SMTP_PASSWORD, TASKFLOW_SEED, TASKFLOW_DEV.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"time"

	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/data"
	"github.com/fletchhq/fletch/data/sqlite"
	"github.com/fletchhq/fletch/examples/taskflow/app"
	taskdb "github.com/fletchhq/fletch/examples/taskflow/db"
	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver/goqite"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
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
	if a.HandleInspectFlag(os.Args[1:], os.Stdout) {
		return nil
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
	srv := &http.Server{Addr: env("TASKFLOW_ADDR", ":8080"), Handler: a.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
	fmt.Printf("taskflow listening on %s\n", srv.Addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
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

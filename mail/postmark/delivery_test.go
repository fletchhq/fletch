package postmark

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fletchhq/fletch/mail"
)

func deliveryMsg() mail.Message {
	return mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Text: "x"}
}

func state(t *testing.T, err error) mail.DeliveryState {
	t.Helper()
	var de *mail.DeliveryError
	if !errors.As(err, &de) {
		t.Fatalf("err = %v, want a *mail.DeliveryError", err)
	}
	return de.State
}

func TestRejectionBeforeAcceptanceIsNotSent(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusTooManyRequests} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"ErrorCode":300,"Message":"Invalid email request."}`))
		}))
		err := New(Token(testToken), Endpoint(srv.URL)).Send(context.Background(), deliveryMsg())
		srv.Close()
		if !errors.Is(err, mail.ErrNotSent) || state(t, err) != mail.DeliveryNotSent {
			t.Errorf("status %d: %v", status, err)
		}
		var api *APIError
		if !errors.As(err, &api) || api.Status != status {
			t.Errorf("status %d: APIError lost: %v", status, err)
		}
	}
}

func TestConnectionRefusedIsNotSent(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	err := New(Token(testToken), Endpoint(url)).Send(context.Background(), deliveryMsg())
	if !errors.Is(err, mail.ErrNotSent) {
		t.Fatalf("err = %v", err)
	}
}

func TestBrokenConnectionAfterTheRequestIsUncertain(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _, _ := w.(http.Hijacker).Hijack()
		c.Close()
	}))
	defer srv.Close()
	err := New(Token(testToken), Endpoint(srv.URL)).Send(context.Background(), deliveryMsg())
	if errors.Is(err, mail.ErrNotSent) || state(t, err) != mail.DeliveryUncertain {
		t.Fatalf("err = %v", err)
	}
}

func TestTimeoutAfterTheRequestIsUncertain(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	client := &http.Client{Timeout: 100 * time.Millisecond}
	err := New(Token(testToken), Endpoint(srv.URL), HTTPClient(client)).Send(context.Background(), deliveryMsg())
	if errors.Is(err, mail.ErrNotSent) || state(t, err) != mail.DeliveryUncertain {
		t.Fatalf("err = %v", err)
	}
}

func TestRedirectIsNotSent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	err := New(Token(testToken), Endpoint(srv.URL)).Send(context.Background(), deliveryMsg())
	if !errors.Is(err, mail.ErrNotSent) {
		t.Fatalf("err = %v", err)
	}
}

func TestServerErrorAndTimeoutAreUncertain(t *testing.T) {
	for _, status := range []int{http.StatusRequestTimeout, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"ErrorCode":300,"Message":"x"}`))
		}))
		err := New(Token(testToken), Endpoint(srv.URL)).Send(context.Background(), deliveryMsg())
		srv.Close()
		if errors.Is(err, mail.ErrNotSent) || state(t, err) != mail.DeliveryUncertain {
			t.Errorf("status %d: %v", status, err)
		}
		var api *APIError
		if !errors.As(err, &api) || api.Status != status {
			t.Errorf("status %d: APIError lost: %v", status, err)
		}
	}
}

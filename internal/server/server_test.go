package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"media-api/internal/config"
)

func TestRunGracefulShutdown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	cfg := &config.Config{App: config.AppConfig{Port: port, RequestTimeout: 5 * time.Second, ReadHeaderTimeout: time.Second}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	inFlight := make(chan struct{})
	release := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(inFlight)
		<-release
		w.WriteHeader(http.StatusOK)
	})
	srv := NewHTTPServer(cfg, h, logger)
	if srv.ReadHeaderTimeout != time.Second || srv.WriteTimeout <= srv.ReadTimeout {
		t.Fatalf("timeouts not applied: %+v", srv)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, srv, 5*time.Second, logger) }()

	// Wait until the server accepts connections.
	var resp *http.Response
	respCh := make(chan *http.Response, 1)
	go func() {
		for range 50 {
			r, err := http.Get("http://" + srv.Addr)
			if err == nil {
				respCh <- r
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		respCh <- nil
	}()

	<-inFlight
	cancel() // SIGTERM equivalent while a request is in flight
	time.Sleep(50 * time.Millisecond)
	close(release)

	resp = <-respCh
	if resp == nil || resp.StatusCode != http.StatusOK {
		t.Fatal("in-flight request was not drained")
	}
	resp.Body.Close()
	if err := <-done; err != nil {
		t.Fatalf("Run returned %v", err)
	}
}

func TestRunReturnsListenError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := &http.Server{Addr: ln.Addr().String(), ReadHeaderTimeout: time.Second}
	if err := Run(context.Background(), srv, time.Second, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
		t.Fatal("expected address-in-use error")
	}
}

func TestNewKeyProviderSecretsManager(t *testing.T) {
	cfg := &config.Config{
		CloudFront: config.CloudFrontConfig{PrivateKeySource: config.KeySourceSecretsManager},
		AWS:        config.AWSConfig{Region: "eu-central-1", SecretName: "test-secret"},
	}
	// Only constructs the client; no AWS call is made.
	kp, err := newKeyProvider(context.Background(), cfg)
	if err != nil || kp == nil {
		t.Fatalf("newKeyProvider: %v", err)
	}
}

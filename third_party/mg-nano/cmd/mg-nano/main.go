// Command mg-nano serves the embedded gateway on a loopback TCP address
// or a unix socket.
//
//	mg-nano -c FILE          serve until SIGINT or SIGTERM
//	mg-nano -c FILE -check   load and build the config, then exit
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	mgnano "github.com/LeanFoundry/mg-nano"
)

// grace is how long running requests may take after a shutdown signal.
const grace = 30 * time.Second

func main() {
	path := flag.String("c", "mg-nano.yaml", "config file (YAML or JSON)")
	check := flag.Bool("check", false, "load and build the config, then exit")
	flag.Parse()
	if err := run(*path, *check); err != nil {
		fmt.Fprintln(os.Stderr, "mg-nano:", err)
		os.Exit(1)
	}
}

func run(path string, check bool) error {
	cfg, err := mgnano.Load(path)
	if err != nil {
		return err
	}
	if !check && cfg.Listen == "" {
		return errors.New("listen is not set")
	}
	if !check && len(cfg.Auth.Keys) == 0 && !local(cfg.Listen) {
		return fmt.Errorf("listen %s is not loopback: set auth.keys", cfg.Listen)
	}
	g, err := mgnano.New(cfg)
	if err != nil {
		return err
	}
	if check {
		return g.Close(context.Background())
	}
	ln, err := listen(cfg.Listen)
	if err != nil {
		_ = g.Close(context.Background())
		return err
	}
	srv := &http.Server{Handler: g.Handler(), ReadHeaderTimeout: time.Minute}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	g.Logger().Info("mg-nano serving", "listen", cfg.Listen, "models", len(cfg.Models))

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	select {
	case s := <-sig:
		g.Logger().Info("mg-nano stopping", "signal", s.String())
	case err = <-served:
	}
	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	if serr := srv.Shutdown(ctx); serr != nil && err == nil {
		err = serr
	}
	if cerr := g.Close(ctx); cerr != nil && err == nil {
		err = cerr
	}
	return err
}

// local reports whether addr is a unix socket or a loopback TCP address.
func local(addr string) bool {
	if strings.HasPrefix(addr, "unix:") {
		return true
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// listen opens host:port, or unix:/path after removing a stale socket file.
// The socket gets mode 0600.
func listen(addr string) (net.Listener, error) {
	sock, ok := strings.CutPrefix(addr, "unix:")
	if !ok {
		return net.Listen("tcp", addr)
	}
	if fi, err := os.Lstat(sock); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("listen %s: exists and is not a socket", addr)
		}
		if c, err := net.Dial("unix", sock); err == nil {
			c.Close()
			return nil, fmt.Errorf("listen %s: another process serves it", addr)
		}
		if err := os.Remove(sock); err != nil {
			return nil, err
		}
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

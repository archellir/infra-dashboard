// infra-dashboard shows what runs on a few servers with a4s, and why something does not. It
// only reads.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/arcbjorn/a4s/operatorapi"

	"github.com/archellir/infra-dashboard/internal/demo"
	"github.com/archellir/infra-dashboard/internal/fleet"
	"github.com/archellir/infra-dashboard/internal/metrics"
	"github.com/archellir/infra-dashboard/internal/web"
)

// settings is the file that --config names.
type settings struct {
	// Title is at the top of every page.
	Title string `json:"title"`
	// EverySeconds is how often each server is asked.
	EverySeconds int              `json:"every_seconds"`
	Servers      []serverSettings `json:"servers"`
	Metrics      *metricsSettings `json:"metrics"`
}

type serverSettings struct {
	Name string `json:"name"`
	// Address is that of --metrics of its a4s server, such as http://192.0.2.10:7481.
	Address string `json:"address"`
	// KeyID is the name of the .pub file in --reader-keys there, and KeyFile the private key.
	KeyID   string `json:"key_id"`
	KeyFile string `json:"key_file"`
}

type metricsSettings struct {
	// URL is that of a server with the query API of Prometheus.
	URL string `json:"url"`
	// Label holds the name of a server, as it is in Servers.
	Label string `json:"label"`
}

var (
	names  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	labels = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

func main() {
	config := flag.String("config", "/etc/infra-dashboard/config.json", "`file` with the servers")
	listen := flag.String("listen", ":8080", "`address` to serve the pages on")
	showDemo := flag.Bool("demo", false, "show invented servers, without a configuration")
	flag.Parse()
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, logger, *config, *listen, *showDemo); err != nil {
		logger.Error("infra-dashboard ends", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, logger *slog.Logger, config, listen string, showDemo bool) error {
	pages := web.Config{Title: "Servers", Logger: logger}
	servers, every := demo.Servers(time.Now()), 2*time.Second
	if showDemo {
		pages.Charts = demo.Charts{}
	} else {
		raw, err := os.ReadFile(config)
		if err != nil {
			return fmt.Errorf("read the settings: %w", err)
		}
		known, err := parse(raw)
		if err != nil {
			return fmt.Errorf("%s: %w", config, err)
		}
		if servers, err = known.sources(filepath.Dir(config)); err != nil {
			return fmt.Errorf("%s: %w", config, err)
		}
		every = time.Duration(known.EverySeconds) * time.Second
		pages.Title = known.Title
		if known.Metrics != nil {
			pages.Charts = &metrics.Client{URL: known.Metrics.URL, Label: known.Metrics.Label}
		}
	}
	pages.Fleet = fleet.New(servers, every, logger)
	handler, err := web.New(ctx, pages)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		// A stream moves its own limit on with everything it sends.
		WriteTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 16 << 10,
	}
	go pages.Fleet.Run(ctx)
	ended := make(chan error, 1)
	go func() { ended <- server.Serve(listener) }()
	logger.Info("serving", "address", listener.Addr().String(), "servers", len(servers))
	select {
	case err := <-ended:
		return err
	case <-ctx.Done():
	}
	closing, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(closing); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

func parse(raw []byte) (settings, error) {
	known := settings{Title: "Servers", EverySeconds: 5}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&known); err != nil {
		return known, err
	}
	if len(known.Servers) == 0 {
		return known, errors.New("servers: name at least one")
	}
	if known.EverySeconds < 1 || known.EverySeconds > 300 {
		return known, errors.New("every_seconds: between 1 and 300")
	}
	seen := make(map[string]bool)
	for i, server := range known.Servers {
		where := fmt.Sprintf("servers[%d]", i)
		switch {
		case !names.MatchString(server.Name):
			return known, fmt.Errorf("%s: name: lowercase letters, digits and dashes", where)
		case seen[server.Name]:
			return known, fmt.Errorf("%s: the name %s is there twice", where, server.Name)
		case server.KeyID == "" || server.KeyFile == "":
			return known, fmt.Errorf("%s: key_id and key_file are required", where)
		}
		if err := checkURL(server.Address); err != nil {
			return known, fmt.Errorf("%s: address: %w", where, err)
		}
		seen[server.Name] = true
	}
	if known.Metrics != nil {
		if known.Metrics.Label == "" {
			known.Metrics.Label = "instance"
		}
		if !labels.MatchString(known.Metrics.Label) {
			return known, errors.New("metrics: label: this is no name of a label")
		}
		if err := checkURL(known.Metrics.URL); err != nil {
			return known, fmt.Errorf("metrics: url: %w", err)
		}
	}
	return known, nil
}

func checkURL(text string) error {
	address, err := url.Parse(text)
	if err != nil || address.Host == "" || address.Scheme != "http" && address.Scheme != "https" {
		return errors.New("it has to begin with http:// or https:// and a host")
	}
	return nil
}

// sources makes a client for every server. A relative key file is beside the settings.
func (s settings) sources(dir string) ([]fleet.Server, error) {
	var servers []fleet.Server
	for _, server := range s.Servers {
		file := server.KeyFile
		if !filepath.IsAbs(file) {
			file = filepath.Join(dir, file)
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("the key of %s: %w", server.Name, err)
		}
		key, err := operatorapi.ParseKey(raw)
		if err != nil {
			return nil, fmt.Errorf("the key of %s in %s: %w", server.Name, file, err)
		}
		servers = append(servers, fleet.Server{Name: server.Name, Source: &operatorapi.Client{
			Address: server.Address, KeyID: server.KeyID, Name: "infra-dashboard", Key: key,
		}})
	}
	return servers, nil
}

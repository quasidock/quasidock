package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Microsoft/go-winio"
	"go.yaml.in/yaml/v4"
)

const cachePrefix = "/mnt/ddev-global-cache/traefik/"

type dockerContainer struct {
	Names []string
	State string
	Ports []struct {
		IP          string
		Type        string
		PrivatePort uint16
		PublicPort  uint16
	}
	NetworkSettings struct {
		Networks map[string]json.RawMessage
	}
}

func main() {
	log.SetFlags(0)
	if len(os.Args) != 3 {
		log.Fatal("usage: ddev-router CONFIG_DIRECTORY RUNTIME_DIRECTORY")
	}
	if err := serve(os.Args[1], os.Args[2]); err != nil {
		log.Fatal(err)
	}
}

func serve(source, runtime string) error {
	endpoint := os.Getenv("QUASIDOCK_DDEV_ENGINE_PIPE")
	client, err := engineClient(endpoint)
	if err != nil {
		return err
	}
	eventsClient, err := engineHTTPClient(endpoint, 0)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	fallback := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Ddev-404-Source", "ddev-router (traefik)")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "<!doctype html><title>DDEV project unavailable</title><h1>No running DDEV project matches this hostname</h1><p>Check the project URL and run ddev start.</p>")
	})}
	defer fallback.Close()
	go func() { _ = fallback.Serve(listener) }()

	dynamic := filepath.Join(runtime, "config")
	if err := os.MkdirAll(dynamic, 0o700); err != nil {
		return err
	}
	static, err := readConfig(filepath.Join(source, ".static_config.yaml"))
	if err != nil {
		return fmt.Errorf("reading DDEV static config: %w", err)
	}
	if err := configureListeners(static, dynamic, os.Getenv("QUASIDOCK_TCP_LISTEN_PORTS")); err != nil {
		return err
	}
	staticPath := filepath.Join(runtime, "traefik.yaml")
	if err := writeConfig(staticPath, static); err != nil {
		return err
	}
	refresh := retainBackends(func() (map[string]string, error) { return discoverBackends(client) }, func(backends map[string]string) error {
		return refreshConfigs(source, dynamic, backends, listener.Addr().String())
	})
	if err := refresh(); err != nil {
		return fmt.Errorf("loading DDEV routes: %w", err)
	}
	stop := make(chan struct{})
	defer close(stop)
	triggers := make(chan struct{}, 1)
	trigger := func() {
		select {
		case triggers <- struct{}{}:
		default:
		}
	}
	go watchEngineEvents(stop, eventsClient, trigger)
	go watchConfigDir(stop, filepath.Join(source, "config"), trigger)
	go watchLoop(stop, triggers, 30*time.Second, 75*time.Millisecond, refresh)
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(filepath.Join(filepath.Dir(binary), "traefik.exe"), "--configFile="+staticPath)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

// retainBackends applies the last backends the Engine API reported. Published
// ports belong to container supervisors and keep serving while the engine
// restarts or is too busy to answer, so an Engine API failure keeps them routed
// instead of sending every request to the fallback page.
func retainBackends(discover func() (map[string]string, error), apply func(map[string]string) error) func() error {
	var known map[string]string
	return func() error {
		backends, err := discover()
		if err == nil {
			known = backends
		}
		if applyErr := apply(known); applyErr != nil {
			return applyErr
		}
		return err
	}
}

func isRouteEvent(action string) bool {
	switch action {
	case "start", "die", "stop", "kill", "destroy", "rename", "restart", "connect", "disconnect":
		return true
	default:
		return false
	}
}

func watchEngineEvents(stop <-chan struct{}, client *http.Client, trigger func()) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-stop
		cancel()
	}()
	eventsURL := "http://quasidock/events?filters=" + url.QueryEscape(`{"type":["container"]}`)
	backoff := time.Second
	reconnected := false
	for {
		if ctx.Err() != nil {
			return
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, eventsURL, nil)
		if err != nil {
			return
		}
		resp, err := client.Do(req)
		if err == nil && resp.StatusCode == http.StatusOK {
			if reconnected {
				trigger()
			}
			reconnected = true
			backoff = time.Second
			dec := json.NewDecoder(resp.Body)
			for {
				var ev struct {
					Action string `json:"Action"`
				}
				if dec.Decode(&ev) != nil {
					break
				}
				if isRouteEvent(ev.Action) {
					trigger()
				}
			}
			_ = resp.Body.Close()
		} else {
			if resp != nil {
				_ = resp.Body.Close()
			}
			reconnected = true
		}
		select {
		case <-stop:
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 5*time.Second)
	}
}

func watchLoop(stop <-chan struct{}, triggers <-chan struct{}, fallback, debounce time.Duration, refresh func() error) {
	var fallbackCh <-chan time.Time
	if fallback > 0 {
		tick := time.NewTicker(fallback)
		defer tick.Stop()
		fallbackCh = tick.C
	}
	var debounceTimer *time.Timer
	var debounceCh <-chan time.Time
	defer func() {
		if debounceTimer != nil {
			debounceTimer.Stop()
		}
	}()
	var last string
	runRefresh := func() {
		err := refresh()
		if err == nil {
			last = ""
		} else if err.Error() != last {
			last = err.Error()
			log.Print(last)
		}
	}
	for {
		select {
		case <-stop:
			return
		case <-triggers:
			if debounce <= 0 {
				runRefresh()
				continue
			}
			if debounceTimer == nil {
				debounceTimer = time.NewTimer(debounce)
				debounceCh = debounceTimer.C
			}
		case <-debounceCh:
			debounceTimer = nil
			debounceCh = nil
			runRefresh()
		case <-fallbackCh:
			if debounceTimer != nil {
				debounceTimer.Stop()
				debounceTimer = nil
				debounceCh = nil
			}
			runRefresh()
		}
	}
}

func engineClient(endpoint string) (*http.Client, error) {
	return engineHTTPClient(endpoint, 3*time.Second)
}

func engineHTTPClient(endpoint string, timeout time.Duration) (*http.Client, error) {
	pipe, ok := strings.CutPrefix(strings.ReplaceAll(endpoint, "\\", "/"), "npipe:////./pipe/")
	if !ok || pipe == "" || strings.ContainsAny(pipe, `/\`) {
		return nil, fmt.Errorf("QUASIDOCK_DDEV_ENGINE_PIPE must point to a local QuasiDock named pipe")
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return winio.DialPipeContext(ctx, `\\.\pipe\`+pipe)
	}}
	return &http.Client{Timeout: timeout, Transport: transport}, nil
}

func discoverBackends(client *http.Client) (map[string]string, error) {
	response, err := client.Get("http://quasidock/containers/json")
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("listing QuasiDock containers: %s", response.Status)
	}
	var containers []dockerContainer
	if err := json.NewDecoder(response.Body).Decode(&containers); err != nil {
		return nil, err
	}
	backends := make(map[string]string)
	for _, container := range containers {
		if container.State != "running" {
			continue
		}
		if _, attached := container.NetworkSettings.Networks["ddev_default"]; !attached {
			continue
		}
		for _, name := range container.Names {
			name = strings.ToLower(strings.TrimPrefix(name, "/"))
			for _, port := range container.Ports {
				if port.Type != "tcp" || port.PublicPort == 0 || (port.IP != "127.0.0.1" && port.IP != "0.0.0.0") {
					continue
				}
				key := fmt.Sprintf("%s:%d", name, port.PrivatePort)
				if backends[key] == "" || port.IP == "127.0.0.1" {
					backends[key] = fmt.Sprintf("127.0.0.1:%d", port.PublicPort)
				}
			}
		}
	}
	return backends, nil
}

func object(value any) map[string]any {
	m, _ := value.(map[string]any)
	return m
}

func configureListeners(config map[string]any, dynamic, ports string) error {
	listeners := make(map[string]string)
	for binding := range strings.SplitSeq(ports, ",") {
		port, listen, _ := strings.Cut(binding, "=")
		p, err := strconv.ParseUint(listen, 10, 16)
		if err == nil && p != 0 {
			listeners[port] = listen
		}
	}
	entries := object(config["entryPoints"])
	if len(entries) == 0 {
		return fmt.Errorf("DDEV static config has no entryPoints")
	}
	for name, raw := range entries {
		entry := object(raw)
		address, _ := entry["address"].(string)
		_, port, _ := net.SplitHostPort(address)
		if listeners[port] == "" {
			return fmt.Errorf("DDEV entrypoint %q uses an unpublished port %q", name, port)
		}
		entry["address"] = "127.0.0.1:" + listeners[port]
	}
	provider := object(object(config["providers"])["file"])
	if provider == nil {
		return fmt.Errorf("DDEV static config has no file provider")
	}
	provider["directory"] = dynamic
	provider["watch"] = true
	resolvers := object(config["certificatesResolvers"])
	delete(resolvers, "acme-tlsChallenge")
	if len(resolvers) == 0 {
		delete(config, "certificatesResolvers")
	}
	return nil
}

func refreshConfigs(source, dynamic string, backends map[string]string, fallback string) error {
	files, err := os.ReadDir(filepath.Join(source, "config"))
	if err != nil {
		return err
	}
	wanted := make(map[string]bool)
	var configErr error
	for _, file := range files {
		name := file.Name()
		if file.IsDir() || (filepath.Ext(name) != ".yaml" && filepath.Ext(name) != ".yml") {
			continue
		}
		config, err := readConfig(filepath.Join(source, "config", name))
		if err != nil {
			configErr = fmt.Errorf("loading %s: %w", name, err)
			continue
		}
		translateRoutes(config, backends, fallback)
		translateCertPaths(config, source)
		if err := writeConfig(filepath.Join(dynamic, name), config); err != nil {
			return err
		}
		wanted[name] = true
	}
	old, err := os.ReadDir(dynamic)
	if err != nil {
		return err
	}
	for _, file := range old {
		if !wanted[file.Name()] && !file.IsDir() {
			if err := os.Remove(filepath.Join(dynamic, file.Name())); err != nil {
				return err
			}
		}
	}
	return configErr
}

func translateRoutes(config map[string]any, backends map[string]string, fallback string) {
	httpConfig := object(config["http"])
	services := object(httpConfig["services"])
	missing := make(map[string]bool)
	for name, raw := range services {
		balancer := object(object(raw)["loadBalancer"])
		if balancer == nil {
			balancer = object(object(raw)["loadbalancer"])
		}
		servers, _ := balancer["servers"].([]any)
		active := servers[:0]
		for _, rawServer := range servers {
			server := object(rawServer)
			address, _ := server["url"].(string)
			u, err := url.Parse(address)
			if err == nil && u.Host == "127.0.0.1:8999" && name == "ddev-router-fallback" {
				u.Host = fallback
				server["url"] = u.String()
			} else if err == nil && strings.HasPrefix(strings.ToLower(u.Hostname()), "ddev-") {
				resolved := backends[strings.ToLower(u.Host)]
				if resolved == "" {
					continue
				}
				u.Host = resolved
				server["url"] = u.String()
			}
			active = append(active, rawServer)
		}
		if len(servers) > 0 && len(active) == 0 {
			missing[name] = true
			delete(services, name)
		} else if len(servers) > 0 {
			balancer["servers"] = active
		}
	}
	routers := object(httpConfig["routers"])
	for name, raw := range routers {
		service, _ := object(raw)["service"].(string)
		if missing[service] {
			delete(routers, name)
		}
	}
	if len(routers) == 0 {
		delete(httpConfig, "routers")
	}
	if len(services) == 0 {
		delete(httpConfig, "services")
	}
	if len(httpConfig) == 0 {
		delete(config, "http")
	}
}

func translateCertPaths(value any, source string) {
	switch value := value.(type) {
	case map[string]any:
		for key, item := range value {
			if key == "certFile" || key == "keyFile" {
				name, _ := item.(string)
				if relative, ok := strings.CutPrefix(name, cachePrefix); ok && filepath.IsLocal(relative) {
					value[key] = filepath.ToSlash(filepath.Join(source, relative))
				}
			}
			translateCertPaths(item, source)
		}
	case []any:
		for _, item := range value {
			translateCertPaths(item, source)
		}
	}
}

func readConfig(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var config map[string]any
	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, err
	}
	return config, nil
}

func writeConfig(path string, config map[string]any) error {
	data, err := yaml.Marshal(config)
	if err != nil {
		return err
	}
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return nil
	}
	file, err := os.CreateTemp(filepath.Dir(path), "traefik-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), path)
}

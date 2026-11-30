package cli

import (
	stdcontext "context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/services"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/spf13/cobra"
)

const (
	traefikDynamicPath   = "/dynamic"
	traefikRouterPrefix  = "traefik.http.routers."
	traefikServicePrefix = "traefik.http.services."
	traefikPortSuffix    = ".loadbalancer.server.port"
)

type traefikConfiguration struct {
	HTTP *traefikHTTPConfiguration `json:"http,omitempty"`
}

type traefikHTTPConfiguration struct {
	Routers  map[string]traefikRouter  `json:"routers"`
	Services map[string]traefikService `json:"services"`
}

type traefikRouter struct {
	Rule        string    `json:"rule"`
	Service     string    `json:"service"`
	EntryPoints []string  `json:"entryPoints"`
	TLS         *struct{} `json:"tls,omitempty"`
}

type traefikService struct {
	LoadBalancer struct {
		Servers []traefikServer `json:"servers"`
	} `json:"loadBalancer"`
}

type traefikServer struct {
	URL string `json:"url"`
}

func newTraefikCmd(ctx *context.Context) *cobra.Command {
	cmd := &cobra.Command{Use: "traefik", Short: "Discover container routes for Traefik"}
	var port uint16
	serve := &cobra.Command{
		Use:   "serve [--port PORT]",
		Short: "Serve Traefik routing configuration on IPv4 loopback",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			cancel, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
			defer stop()
			return serveTraefik(cancel, ctx, port)
		},
	}
	serve.Flags().Uint16Var(&port, "port", 18080, "Loopback port (0 chooses a free port)")
	cmd.AddCommand(serve)
	return cmd
}

func serveTraefik(cancel stdcontext.Context, ctx *context.Context, port uint16) error {
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
	if err != nil {
		return fmt.Errorf("listen for Traefik discovery: %w", err)
	}
	defer listener.Close()

	if _, err := fmt.Fprintf(ctx.Stdout, "http://%s%s\n", listener.Addr(), traefikDynamicPath); err != nil {
		return err
	}
	server := &http.Server{
		Handler:           traefikHandler(func() ([]store.ContainerRecord, error) { return ctx.Store.ListContainers(false) }, ctx.Note),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	stop := stdcontext.AfterFunc(cancel, func() { _ = server.Close() })
	defer stop()
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func traefikHandler(list func() ([]store.ContainerRecord, error), note func(string, ...any)) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+traefikDynamicPath, func(w http.ResponseWriter, _ *http.Request) {
		containers, err := list()
		if err != nil {
			note("traefik discovery: %v", err)
			http.Error(w, "could not read container state", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(traefikRoutes(containers, note)); err != nil {
			note("traefik discovery: sending configuration: %v", err)
		}
	})
	return mux
}

func traefikRoutes(containers []store.ContainerRecord, note func(string, ...any)) traefikConfiguration {
	config := traefikHTTPConfiguration{
		Routers:  make(map[string]traefikRouter),
		Services: make(map[string]traefikService),
	}
	type match struct{ entryPoint, rule string }
	seen := make(map[match]string)
	for _, container := range containers {
		labels := container.Config.Labels
		if !container.State.Running || container.State.Paused || container.State.Restarting || labels["traefik.enable"] != "true" {
			continue
		}
		ports := traefikPorts(container.NetworkSettings)
		servicePorts := make(map[string]string)
		for key, value := range labels {
			if name, ok := traefikLabelName(key, traefikServicePrefix, traefikPortSuffix); ok {
				servicePorts[name] = value
			}
		}
		for _, key := range slices.Sorted(maps.Keys(labels)) {
			name, ok := traefikLabelName(key, traefikRouterPrefix, ".rule")
			if !ok {
				continue
			}
			rule := strings.TrimSpace(labels[key])
			prefix := traefikRouterPrefix + name
			id := "qd-" + container.ID + "-" + name
			router := traefikRouter{Rule: rule, Service: id, EntryPoints: []string{"web"}}
			switch labels[prefix+".tls"] {
			case "", "false":
			case "true":
				router.TLS = &struct{}{}
				router.EntryPoints[0] = "websecure"
			default:
				note("traefik discovery: %s router %s: tls must be true or false", container.BareName(), name)
				continue
			}
			if rule == "" {
				note("traefik discovery: %s router %s: missing rule", container.BareName(), name)
				continue
			}
			url, err := traefikBackend(name, labels[prefix+".service"], servicePorts, ports)
			if err != nil {
				note("traefik discovery: %s router %s: %v", container.BareName(), name, err)
				continue
			}
			key := match{router.EntryPoints[0], rule}
			if previous, ok := seen[key]; ok {
				delete(config.Routers, previous)
				delete(config.Services, previous)
				note("traefik discovery: %s router %s: duplicate rule %q on %s", container.BareName(), name, rule, key.entryPoint)
				continue
			}
			seen[key] = id
			var service traefikService
			service.LoadBalancer.Servers = []traefikServer{{URL: url}}
			config.Routers[id] = router
			config.Services[id] = service
		}
	}
	if len(config.Routers) == 0 {
		// The HTTP provider accepts {} to clear routes, but rejects empty nested maps.
		return traefikConfiguration{}
	}
	return traefikConfiguration{HTTP: &config}
}

func traefikLabelName(key, prefix, suffix string) (string, bool) {
	name, ok := strings.CutPrefix(key, prefix)
	if !ok {
		return "", false
	}
	name, ok = strings.CutSuffix(name, suffix)
	if !ok || name == "" {
		return "", false
	}
	for _, ch := range name {
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '_') {
			return "", false
		}
	}
	return name, true
}

func traefikBackend(router, service string, servicePorts map[string]string, ports map[uint16]uint16) (string, error) {
	if service == "" {
		if _, ok := servicePorts[router]; ok {
			service = router
		} else if len(servicePorts) == 1 {
			for name := range servicePorts {
				service = name
			}
		}
	}
	if service != "" {
		value, ok := servicePorts[service]
		if !ok {
			return "", fmt.Errorf("service %q needs a loadbalancer.server.port label", service)
		}
		target, err := strconv.ParseUint(value, 10, 16)
		if err != nil || target == 0 {
			return "", fmt.Errorf("invalid target port %q for service %q", value, service)
		}
		if port := ports[uint16(target)]; port != 0 {
			return fmt.Sprintf("http://127.0.0.1:%d", port), nil
		}
		return "", fmt.Errorf("target port %d has no eligible host binding", target)
	}
	if len(servicePorts) == 0 && len(ports) == 1 {
		for _, port := range ports {
			return fmt.Sprintf("http://127.0.0.1:%d", port), nil
		}
	}
	if len(ports) == 0 {
		return "", errors.New("no eligible published port")
	}
	return "", errors.New("ambiguous target port; select a service and set its loadbalancer.server.port label")
}

func traefikPorts(settings *store.ContainerNetworkSettings) map[uint16]uint16 {
	ports := make(map[uint16]uint16)
	if settings == nil {
		return ports
	}
	for key, bindings := range settings.Ports {
		target, err := strconv.ParseUint(strings.TrimSuffix(key, "/tcp"), 10, 16)
		if err != nil || target == 0 || key != services.PortKey(uint16(target)) {
			continue
		}
		var loopback, wildcard uint16
		for _, binding := range bindings {
			port, err := strconv.ParseUint(binding.HostPort, 10, 16)
			if err != nil || port == 0 {
				continue
			}
			switch binding.HostIP {
			case "127.0.0.1":
				if loopback == 0 || uint16(port) < loopback {
					loopback = uint16(port)
				}
			case "0.0.0.0":
				if wildcard == 0 || uint16(port) < wildcard {
					wildcard = uint16(port)
				}
			}
		}
		if loopback != 0 {
			ports[uint16(target)] = loopback
		} else if wildcard != 0 {
			ports[uint16(target)] = wildcard
		}
	}
	return ports
}

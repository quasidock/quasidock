package dockerapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/run"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/win32"
)

var dockerNetworkNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

type dockerNetworkEndpoint struct {
	Name        string `json:"Name"`
	EndpointID  string `json:"EndpointID"`
	MacAddress  string `json:"MacAddress"`
	IPv4Address string `json:"IPv4Address"`
	IPv6Address string `json:"IPv6Address"`
}

type dockerNetwork struct {
	Name       string                           `json:"Name"`
	Id         string                           `json:"Id"`
	Created    string                           `json:"Created"`
	Scope      string                           `json:"Scope"`
	Driver     string                           `json:"Driver"`
	EnableIPv6 bool                             `json:"EnableIPv6"`
	Internal   bool                             `json:"Internal"`
	Attachable bool                             `json:"Attachable"`
	Ingress    bool                             `json:"Ingress"`
	IPAM       map[string]any                   `json:"IPAM"`
	Options    map[string]string                `json:"Options"`
	Labels     map[string]string                `json:"Labels"`
	Containers map[string]dockerNetworkEndpoint `json:"Containers"`
}

func (s *Server) syntheticBridgeNetwork(containers []store.ContainerRecord) dockerNetwork {
	attached := make(map[string]dockerNetworkEndpoint)
	for _, c := range containers {
		if !c.State.Running {
			continue
		}
		if c.NetworkSettings != nil && len(c.NetworkSettings.Networks) > 0 {
			continue
		}
		if len(c.HostConfig.BridgeNetworks) > 0 {
			continue
		}
		attached[c.ID] = dockerNetworkEndpoint{
			Name:        c.BareName(),
			EndpointID:  "qd-" + c.ShortID(),
			IPv4Address: "127.0.0.1/32",
		}
	}
	return dockerNetwork{
		Name:       defaultBridgeName,
		Id:         defaultBridgeID,
		Created:    "2025-01-01T00:00:00Z",
		Scope:      "local",
		Driver:     "bridge",
		Attachable: true,
		IPAM: map[string]any{
			"Driver":  "default",
			"Options": map[string]string{},
			"Config":  []map[string]string{{"Subnet": "127.0.0.0/8", "Gateway": "127.0.0.1"}},
		},
		Options:    map[string]string{},
		Labels:     map[string]string{},
		Containers: attached,
	}
}

func buildDockerBridgeNetwork(network store.BridgeNetwork, containers []store.ContainerRecord) dockerNetwork {
	attached := make(map[string]dockerNetworkEndpoint)
	for _, c := range containers {
		if _, ok := c.HostConfig.BridgeNetworks[network.ID]; !ok || !c.State.Running {
			continue
		}
		endpoint := loopbackDockerEndpoint(c, network.ID)
		attachment := dockerNetworkEndpoint{Name: c.BareName(), EndpointID: endpoint.EndpointID}
		if endpoint.IPAddress != "" {
			attachment.IPv4Address = fmt.Sprintf("%s/%d", endpoint.IPAddress, endpoint.IPPrefixLen)
		}
		attached[c.ID] = attachment
	}
	labels := network.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	return dockerNetwork{
		Name:       network.Name,
		Id:         network.ID,
		Created:    network.Created.Format(time.RFC3339Nano),
		Scope:      "local",
		Driver:     defaultBridgeName,
		Attachable: true,
		IPAM: map[string]any{
			"Driver":  "default",
			"Options": map[string]string{},
			"Config":  []any{},
		},
		Options:    map[string]string{},
		Labels:     labels,
		Containers: attached,
	}
}

func (s *Server) listHCNGraceful() ([]win32.HCNNetwork, error) {
	if s.network.List == nil {
		return nil, nil
	}
	nets, err := s.network.List()
	if errors.Is(err, win32.ErrHCNUnavailable) || errors.Is(err, fs.ErrPermission) {
		return nil, nil
	}
	return nets, err
}

func (s *Server) buildHCNDockerNetwork(n win32.HCNNetwork, containers []store.ContainerRecord) dockerNetwork {
	attached := make(map[string]dockerNetworkEndpoint)
	for _, c := range containers {
		if c.NetworkSettings == nil {
			continue
		}
		for netID, att := range c.NetworkSettings.Networks {
			if strings.EqualFold(netID, n.ID) || strings.EqualFold(att.Name, n.Name) {
				addr := att.IPAddress
				if addr != "" && att.IPPrefixLen > 0 {
					addr = fmt.Sprintf("%s/%d", addr, att.IPPrefixLen)
				}
				attached[c.ID] = dockerNetworkEndpoint{
					Name:        c.BareName(),
					EndpointID:  att.EndpointID,
					IPv4Address: addr,
				}
			}
		}
	}
	return dockerNetwork{
		Name:       n.Name,
		Id:         n.ID,
		Created:    "2025-01-01T00:00:00Z",
		Scope:      "local",
		Driver:     n.Driver,
		Internal:   n.Driver == "private",
		Attachable: n.Driver == "private",
		IPAM: map[string]any{
			"Driver":  "default",
			"Options": map[string]string{},
			"Config":  []any{},
		},
		Options:    map[string]string{},
		Labels:     map[string]string{},
		Containers: attached,
	}
}

func (s *Server) handleNetworkList(w http.ResponseWriter, r *http.Request) {
	filters, err := parseDockerFilters(r.URL.Query().Get("filters"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	containers, _ := s.base.Store.ListContainers(false)
	bridgeNets, err := s.base.Store.ListBridgeNetworks()
	if err != nil {
		writeMappedError(w, err)
		return
	}
	hcnNets, err := s.listHCNGraceful()
	if err != nil {
		writeMappedError(w, err)
		return
	}

	all := []dockerNetwork{s.syntheticBridgeNetwork(containers)}
	bridgeNames := map[string]bool{defaultBridgeName: true}
	for _, network := range bridgeNets {
		all = append(all, buildDockerBridgeNetwork(network, containers))
		bridgeNames[strings.ToLower(network.Name)] = true
	}
	for _, n := range hcnNets {
		if bridgeNames[strings.ToLower(n.Name)] {
			continue
		}
		all = append(all, s.buildHCNDockerNetwork(n, containers))
	}
	sort.Slice(all, func(i, j int) bool {
		return strings.ToLower(all[i].Name) < strings.ToLower(all[j].Name)
	})

	out := make([]dockerNetwork, 0, len(all))
	for _, n := range all {
		if networkMatchesFilters(n, filters) {
			out = append(out, n)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func networkMatchesFilters(n dockerNetwork, filters map[string][]string) bool {
	for key, values := range filters {
		if len(values) == 0 {
			continue
		}
		matched := false
		for _, val := range values {
			switch key {
			case "id":
				matched = matched || strings.HasPrefix(strings.ToLower(n.Id), strings.ToLower(val))
			case "name":
				if re, err := regexp.Compile(val); err == nil {
					matched = matched || re.MatchString(n.Name)
				} else {
					matched = matched || strings.Contains(strings.ToLower(n.Name), strings.ToLower(val))
				}
			case "driver":
				matched = matched || strings.EqualFold(n.Driver, val)
			case "scope":
				matched = matched || strings.EqualFold(n.Scope, val)
			case "label", "label!":
				k, v, has := strings.Cut(val, "=")
				filter := store.LabelFilter{Key: k, Value: v, HasValue: has}
				matched = matched || filter.Matches(n.Labels) == (key == "label")
			case "type":
				switch val {
				case "builtin":
					matched = matched || n.Id == defaultBridgeID
				case "custom":
					matched = matched || n.Id != defaultBridgeID
				}
			default:
				matched = true
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func (s *Server) handleNetworkInspect(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	containers, _ := s.base.Store.ListContainers(false)
	if strings.EqualFold(target, defaultBridgeName) || strings.EqualFold(target, defaultBridgeID) {
		writeJSON(w, http.StatusOK, s.syntheticBridgeNetwork(containers))
		return
	}
	bridgeNets, err := s.base.Store.ListBridgeNetworks()
	if err != nil {
		writeMappedError(w, err)
		return
	}
	bridge, err := store.FindBridgeNetwork(bridgeNets, target)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	if bridge != nil {
		writeJSON(w, http.StatusOK, buildDockerBridgeNetwork(*bridge, containers))
		return
	}
	all, err := s.listHCNGraceful()
	if err != nil {
		writeMappedError(w, err)
		return
	}
	netObj, err := win32.ResolveHCNNetwork(target, all)
	if err != nil {
		writeError(w, http.StatusNotFound, fmt.Sprintf("network %s not found", target))
		return
	}
	out := s.buildHCNDockerNetwork(netObj, containers)
	if s.network.Inspect != nil {
		if details, err := s.network.Inspect(netObj.ID); err == nil && details.Properties != nil {
			out.Options = map[string]string{}
			for k, v := range details.Properties {
				if str, ok := v.(string); ok {
					out.Options[k] = str
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleNetworkCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name       string            `json:"Name"`
		Driver     string            `json:"Driver"`
		Labels     map[string]string `json:"Labels"`
		Internal   bool              `json:"Internal"`
		EnableIPv6 bool              `json:"EnableIPv6"`
		Options    map[string]string `json:"Options"`
		IPAM       *struct {
			Driver  string
			Options map[string]string
			Config  []json.RawMessage
		} `json:"IPAM"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid network create payload: "+err.Error())
		return
	}
	name := strings.TrimSpace(body.Name)
	if !dockerNetworkNamePattern.MatchString(name) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid network name %q", name))
		return
	}
	if strings.EqualFold(name, defaultBridgeName) {
		writeError(w, http.StatusConflict, fmt.Sprintf("network %q already exists", name))
		return
	}
	driver := strings.ToLower(strings.TrimSpace(body.Driver))
	if driver == "" || driver == defaultBridgeName {
		customIPAM := body.IPAM != nil && ((body.IPAM.Driver != "" && body.IPAM.Driver != "default") || len(body.IPAM.Options) != 0 || len(body.IPAM.Config) != 0)
		if body.Internal || body.EnableIPv6 || len(body.Options) != 0 || customIPAM {
			writeError(w, http.StatusBadRequest, "loopback bridge networks do not support internal mode, IPv6, driver options, or custom IPAM")
			return
		}
		network, err := s.base.Store.CreateBridgeNetwork(name, body.Labels)
		if err != nil {
			writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]string{"Id": network.ID, "Warning": ""})
		return
	}
	bridgeNets, err := s.base.Store.ListBridgeNetworks()
	if err != nil {
		writeMappedError(w, err)
		return
	}
	for _, network := range bridgeNets {
		if strings.EqualFold(network.Name, name) {
			writeError(w, http.StatusConflict, fmt.Sprintf("network %q already exists", network.Name))
			return
		}
	}
	if s.network.List == nil || s.network.CreatePrivate == nil {
		writeError(w, http.StatusNotImplemented, "Windows HCN network backend unavailable")
		return
	}
	all, err := s.network.List()
	if err != nil {
		writeMappedError(w, err)
		return
	}
	for _, n := range all {
		if strings.EqualFold(n.Name, name) {
			writeError(w, http.StatusConflict, fmt.Sprintf("network %q already exists", n.Name))
			return
		}
	}
	var trackErr error
	id, err := s.network.CreatePrivate(name, func(id string) error {
		trackErr = s.base.Store.TrackNetwork(id)
		return trackErr
	})
	if trackErr != nil {
		writeMappedError(w, fmt.Errorf("record ownership for network %q: %w", name, trackErr))
		return
	}
	if err != nil {
		writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{
		"Id":      id,
		"Warning": "",
	})
}

func (s *Server) handleNetworkDelete(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	if strings.EqualFold(target, defaultBridgeName) || strings.EqualFold(target, defaultBridgeID) {
		writeError(w, http.StatusForbidden, "bridge is a pre-defined network and cannot be removed")
		return
	}
	removed, err := s.base.Store.RemoveBridgeNetwork(target)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	if removed {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if s.network.LockMutation == nil || s.network.List == nil || s.network.DeleteNetwork == nil {
		writeError(w, http.StatusNotImplemented, "Windows HCN network backend unavailable")
		return
	}
	release, err := s.network.LockMutation()
	if err != nil {
		writeMappedError(w, err)
		return
	}
	defer release()

	all, err := s.network.List()
	if err != nil {
		writeMappedError(w, err)
		return
	}
	network, err := win32.ResolveHCNNetwork(target, all)
	if err != nil {
		writeError(w, http.StatusNotFound, fmt.Sprintf("network %s not found", target))
		return
	}
	if network.Driver != "private" {
		writeError(w, http.StatusForbidden, fmt.Sprintf("driver %s is protected; only private networks can be removed", network.Driver))
		return
	}
	var userErr error
	err = s.base.Store.WithContainerNetworkUsers(nil, func(users map[string]*store.ContainerRecord) {
		if user := users[network.ID]; user != nil {
			userErr = fmt.Errorf("network %q is referenced by container %s (%s)", network.Name, user.ShortID(), user.BareName())
			return
		}
		if s.network.HasEndpoints != nil {
			if inUse, checkErr := s.network.HasEndpoints(network.ID); checkErr != nil {
				userErr = checkErr
				return
			} else if inUse {
				userErr = errors.New("network has active Windows endpoints")
				return
			}
		}
		userErr = s.network.DeleteNetwork(network.ID)
	})
	if err != nil {
		writeMappedError(w, err)
		return
	}
	if userErr != nil {
		writeMappedError(w, userErr)
		return
	}
	_ = s.base.Store.ForgetNetwork(network.ID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleNetworkConnect(w http.ResponseWriter, r *http.Request) {
	s.handleNetworkMembership(w, r, true)
}

func (s *Server) handleNetworkDisconnect(w http.ResponseWriter, r *http.Request) {
	s.handleNetworkMembership(w, r, false)
}

func (s *Server) handleNetworkMembership(w http.ResponseWriter, r *http.Request, connect bool) {
	targetNet := r.PathValue("id")
	var body struct {
		Container      string                 `json:"Container"`
		Force          bool                   `json:"Force"`
		EndpointConfig dockerEndpointSettings `json:"EndpointConfig"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid network membership payload: "+err.Error())
		return
	}
	if strings.TrimSpace(body.Container) == "" {
		writeError(w, http.StatusBadRequest, "Container is required")
		return
	}
	if strings.EqualFold(targetNet, defaultBridgeName) || strings.EqualFold(targetNet, defaultBridgeID) {
		// Default loopback network is implicitly available; verify container exists.
		if _, err := s.base.Store.ResolveContainer(body.Container); err != nil {
			writeMappedError(w, err)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	if err := s.changeContainerNetwork(s.requestContext(), body.Container, targetNet, connect, body.Force, body.EndpointConfig.Aliases); err != nil {
		writeMappedError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) changeContainerNetwork(ctx *context.Context, container, target string, connect, force bool, aliases []string) error {
	handled, err := ctx.Store.ChangeContainerBridgeNetwork(container, target, connect, force, aliases)
	if err != nil || handled {
		return err
	}
	if connect && (s.network.List == nil || s.network.PrivateSubnet == nil) {
		return fmt.Errorf("network %q: %w", target, win32.ErrHCNNetworkNotFound)
	}
	return run.ChangeContainerNetwork(ctx, container, target, connect, s.network.List, s.network.PrivateSubnet)
}

func (s *Server) handleNetworkPrune(w http.ResponseWriter, r *http.Request) {
	filters, err := parseDockerFilters(r.URL.Query().Get("filters"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var until []time.Time
	for _, raw := range filters["until"] {
		ts, parseErr := parseDockerTime(raw, time.Now())
		if parseErr != nil {
			writeError(w, http.StatusBadRequest, parseErr.Error())
			return
		}
		until = append(until, ts)
	}
	labels := map[string][]string{"label": filters["label"], "label!": filters["label!"]}
	hcnDeleted, err := s.pruneHCNNetworks(until, labels)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	bridgeDeleted, err := s.base.Store.PruneBridgeNetworks(func(network store.BridgeNetwork) bool {
		return store.PruneBefore(network.Created, until) && networkMatchesFilters(dockerNetwork{Labels: network.Labels}, labels)
	})
	if err != nil {
		writeMappedError(w, err)
		return
	}
	deleted := append([]string{}, hcnDeleted...)
	writeJSON(w, http.StatusOK, map[string]any{"NetworksDeleted": append(deleted, bridgeDeleted...)})
}

func (s *Server) pruneHCNNetworks(until []time.Time, labels map[string][]string) ([]string, error) {
	// HCN networks have no Docker labels.
	if !networkMatchesFilters(dockerNetwork{}, labels) {
		return nil, nil
	}
	if s.network.LockMutation == nil || s.network.List == nil || s.network.DeleteNetwork == nil {
		return nil, nil
	}
	release, err := s.network.LockMutation()
	if err != nil {
		if errors.Is(err, win32.ErrHCNUnavailable) || errors.Is(err, fs.ErrPermission) {
			return nil, nil
		}
		return nil, err
	}
	defer release()

	all, err := s.network.List()
	if err != nil {
		if errors.Is(err, win32.ErrHCNUnavailable) || errors.Is(err, fs.ErrPermission) {
			return nil, nil
		}
		return nil, err
	}
	tracked, err := s.base.Store.TrackedNetworkIDs()
	if err != nil {
		return nil, err
	}
	live := make(map[string]win32.HCNNetwork, len(all))
	for _, n := range all {
		live[n.ID] = n
	}
	var deleted []string
	stale := []string{}
	var candidates []win32.HCNNetwork
	for _, id := range tracked {
		n, ok := live[id]
		if !ok {
			stale = append(stale, id)
			continue
		}
		if n.Driver != "private" {
			continue
		}
		if len(until) > 0 {
			info, statErr := os.Lstat(s.base.Store.Path("networks", id))
			if statErr != nil || !info.Mode().IsRegular() || !store.PruneBefore(info.ModTime(), until) {
				continue
			}
		}
		candidates = append(candidates, n)
	}
	if len(candidates) > 0 {
		err = s.base.Store.WithContainerNetworkUsers(nil, func(users map[string]*store.ContainerRecord) {
			for _, n := range candidates {
				if users[n.ID] != nil {
					continue
				}
				if s.network.HasEndpoints != nil {
					if inUse, checkErr := s.network.HasEndpoints(n.ID); checkErr != nil || inUse {
						continue
					}
				}
				if delErr := s.network.DeleteNetwork(n.ID); delErr == nil {
					deleted = append(deleted, n.Name)
					stale = append(stale, n.ID)
				}
			}
		})
		if err != nil {
			return nil, err
		}
	}
	for _, id := range stale {
		_ = s.base.Store.ForgetNetwork(id)
	}
	return deleted, nil
}

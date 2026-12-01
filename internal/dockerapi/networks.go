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
	hcnNets, err := s.listHCNGraceful()
	if err != nil {
		writeMappedError(w, err)
		return
	}

	all := []dockerNetwork{s.syntheticBridgeNetwork(containers)}
	for _, n := range hcnNets {
		if strings.EqualFold(n.Name, defaultBridgeName) {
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
		Name           string            `json:"Name"`
		CheckDuplicate bool              `json:"CheckDuplicate"`
		Driver         string            `json:"Driver"`
		Labels         map[string]string `json:"Labels"`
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
		Container string `json:"Container"`
		Force     bool   `json:"Force"`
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
	reqCtx := s.requestContext()
	if err := run.ChangeContainerNetwork(reqCtx, body.Container, targetNet, connect, s.network.List, s.network.PrivateSubnet); err != nil {
		writeMappedError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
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
	if s.network.LockMutation == nil || s.network.List == nil || s.network.DeleteNetwork == nil {
		writeJSON(w, http.StatusOK, map[string]any{"NetworksDeleted": []string{}})
		return
	}
	release, err := s.network.LockMutation()
	if err != nil {
		if errors.Is(err, win32.ErrHCNUnavailable) || errors.Is(err, fs.ErrPermission) {
			writeJSON(w, http.StatusOK, map[string]any{"NetworksDeleted": []string{}})
			return
		}
		writeMappedError(w, err)
		return
	}
	defer release()

	all, err := s.network.List()
	if err != nil {
		if errors.Is(err, win32.ErrHCNUnavailable) || errors.Is(err, fs.ErrPermission) {
			writeJSON(w, http.StatusOK, map[string]any{"NetworksDeleted": []string{}})
			return
		}
		writeMappedError(w, err)
		return
	}
	tracked, err := s.base.Store.TrackedNetworkIDs()
	if err != nil {
		writeMappedError(w, err)
		return
	}
	live := make(map[string]win32.HCNNetwork, len(all))
	for _, n := range all {
		live[n.ID] = n
	}
	deleted := []string{}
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
			writeMappedError(w, err)
			return
		}
	}
	for _, id := range stale {
		_ = s.base.Store.ForgetNetwork(id)
	}
	writeJSON(w, http.StatusOK, map[string]any{"NetworksDeleted": deleted})
}

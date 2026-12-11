package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

// BridgeNetwork is a named network backed by Quasidock's default loopback networking.
type BridgeNetwork struct {
	ID      string            `json:"Id"`
	Name    string            `json:"Name"`
	Created time.Time         `json:"Created"`
	Labels  map[string]string `json:"Labels,omitempty"`
}

// The container index lock protects both the network catalog and saved memberships.
func (s *Store) readBridgeNetworksNoLock() ([]BridgeNetwork, error) {
	data, err := os.ReadFile(s.Path("bridge-networks.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var networks []BridgeNetwork
	if err := json.Unmarshal(data, &networks); err != nil {
		return nil, fmt.Errorf("read bridge networks: %w", err)
	}
	return networks, nil
}

func (s *Store) writeBridgeNetworksNoLock(networks []BridgeNetwork) error {
	data, err := json.MarshalIndent(networks, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.TmpPath("bridge-networks")
	defer func() { _ = os.Remove(tmp) }()
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return RenameRetrying(tmp, s.Path("bridge-networks.json"), 5000)
}

func (s *Store) ListBridgeNetworks() ([]BridgeNetwork, error) {
	lock, err := s.containersLock(false)
	if err != nil {
		return nil, err
	}
	defer lock.Release()
	return s.readBridgeNetworksNoLock()
}

func (s *Store) CreateBridgeNetwork(name string, labels map[string]string) (BridgeNetwork, error) {
	lock, err := s.containersLock(true)
	if err != nil {
		return BridgeNetwork{}, err
	}
	defer lock.Release()
	networks, err := s.readBridgeNetworksNoLock()
	if err != nil {
		return BridgeNetwork{}, err
	}
	for _, network := range networks {
		if strings.EqualFold(network.Name, name) {
			return BridgeNetwork{}, fmt.Errorf("network %q already exists", network.Name)
		}
	}
	id, err := generateContainerID()
	if err != nil {
		return BridgeNetwork{}, err
	}
	network := BridgeNetwork{ID: id, Name: name, Created: time.Now().UTC(), Labels: labels}
	return network, s.writeBridgeNetworksNoLock(append(networks, network))
}

// FindBridgeNetwork accepts a full ID, a name, or an unambiguous ID prefix.
func FindBridgeNetwork(networks []BridgeNetwork, target string) (*BridgeNetwork, error) {
	id := strings.ToLower(target)
	var named, prefixed *BridgeNetwork
	prefixCount := 0
	for i := range networks {
		network := &networks[i]
		if network.ID == id {
			return network, nil
		}
		if strings.EqualFold(network.Name, target) {
			named = network
		}
		if len(id) >= 2 && strings.HasPrefix(network.ID, id) {
			prefixed = network
			prefixCount++
		}
	}
	if named != nil {
		return named, nil
	}
	if prefixCount > 1 {
		return nil, fmt.Errorf("invalid network ID prefix %q: multiple networks match", target)
	}
	return prefixed, nil
}

func (s *Store) RemoveBridgeNetwork(target string) (bool, error) {
	lock, err := s.containersLock(true)
	if err != nil {
		return false, err
	}
	defer lock.Release()
	networks, err := s.readBridgeNetworksNoLock()
	if err != nil {
		return false, err
	}
	network, err := FindBridgeNetwork(networks, target)
	if err != nil || network == nil {
		return false, err
	}
	users, err := s.bridgeNetworkUsersNoLock()
	if err != nil {
		return false, err
	}
	if user := users[network.ID]; user != nil {
		return true, fmt.Errorf("network %q is referenced by container %s (%s)", network.Name, user.ShortID(), user.BareName())
	}
	id := network.ID
	networks = slices.DeleteFunc(networks, func(network BridgeNetwork) bool { return network.ID == id })
	return true, s.writeBridgeNetworksNoLock(networks)
}

func (s *Store) PruneBridgeNetworks(match func(BridgeNetwork) bool) ([]string, error) {
	lock, err := s.containersLock(true)
	if err != nil {
		return nil, err
	}
	defer lock.Release()
	networks, err := s.readBridgeNetworksNoLock()
	if err != nil || len(networks) == 0 {
		return nil, err
	}
	users, err := s.bridgeNetworkUsersNoLock()
	if err != nil {
		return nil, err
	}
	var removed []string
	networks = slices.DeleteFunc(networks, func(network BridgeNetwork) bool {
		if users[network.ID] != nil || !match(network) {
			return false
		}
		removed = append(removed, network.Name)
		return true
	})
	if len(removed) == 0 {
		return nil, nil
	}
	return removed, s.writeBridgeNetworksNoLock(networks)
}

func (s *Store) bridgeNetworkUsersNoLock() (map[string]*ContainerRecord, error) {
	containers, err := s.rawContainersNoLock()
	if err != nil {
		return nil, err
	}
	users := make(map[string]*ContainerRecord)
	for i := range containers {
		for id := range containers[i].HostConfig.BridgeNetworks {
			users[id] = &containers[i]
		}
	}
	return users, nil
}

// ChangeContainerBridgeNetwork updates a saved loopback membership if target
// names a bridge network. A missing target can be resolved by the HCN backend.
func (s *Store) ChangeContainerBridgeNetwork(container, target string, connect, force bool, aliases []string) (bool, error) {
	lock, err := s.containersLock(true)
	if err != nil {
		return false, err
	}
	defer lock.Release()
	networks, err := s.readBridgeNetworksNoLock()
	if err != nil {
		return false, err
	}
	network, err := FindBridgeNetwork(networks, target)
	if err != nil || network == nil {
		return false, err
	}
	containers, err := s.listContainersNoLock(true)
	if err != nil {
		return true, err
	}
	rec, err := resolveContainer(container, containers)
	if err != nil {
		return true, err
	}
	_, attached := rec.HostConfig.BridgeNetworks[network.ID]
	switch {
	case connect && attached:
		return true, fmt.Errorf("network %q is already connected to container %s", network.Name, rec.ShortID())
	case connect:
		if rec.HostConfig.BridgeNetworks == nil {
			rec.HostConfig.BridgeNetworks = make(map[string]string)
		}
		rec.HostConfig.BridgeNetworks[network.ID] = network.Name
		if len(aliases) > 0 {
			if rec.HostConfig.BridgeAliases == nil {
				rec.HostConfig.BridgeAliases = make(map[string][]string)
			}
			rec.HostConfig.BridgeAliases[network.ID] = aliases
		}
	case attached:
		delete(rec.HostConfig.BridgeNetworks, network.ID)
		delete(rec.HostConfig.BridgeAliases, network.ID)
	case force:
		return true, nil
	default:
		return true, fmt.Errorf("network %q is not connected to container %s", network.Name, rec.ShortID())
	}
	return true, s.writeContainerStateNoLock(rec)
}

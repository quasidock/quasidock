package compose

import (
	"fmt"
	"sort"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
)

// StartupOrder returns the selected services (plus transitive dependencies when
// includeDeps is true) in topological startup order: dependencies appear before
// dependents. It also validates dependency references, cycles, and conditions.
func StartupOrder(project *types.Project, selected []string, includeDeps bool) ([]string, error) {
	adj, err := serviceDependencies(project)
	if err != nil {
		return nil, err
	}

	targetSet := make(map[string]bool)
	if len(selected) == 0 {
		for name := range project.Services {
			targetSet[name] = true
		}
	} else {
		for _, name := range selected {
			if _, ok := project.Services[name]; !ok {
				if _, disabled := project.DisabledServices[name]; disabled {
					return nil, fmt.Errorf("service %q is disabled by profiles", name)
				}
				return nil, fmt.Errorf("no such service: %q", name)
			}
			targetSet[name] = true
		}
		if includeDeps {
			queue := make([]string, 0, len(selected))
			for _, name := range selected {
				queue = append(queue, name)
			}
			for len(queue) > 0 {
				cur := queue[0]
				queue = queue[1:]
				for _, dep := range adj[cur] {
					if !targetSet[dep] {
						targetSet[dep] = true
						queue = append(queue, dep)
					}
				}
			}
		}
	}

	// Build induced subgraph over targetSet.
	// Edge dep -> svc means dep must start before svc.
	inDegree := make(map[string]int, len(targetSet))
	dependents := make(map[string][]string, len(targetSet))
	for svc := range targetSet {
		inDegree[svc] = 0
	}
	for svc := range targetSet {
		for _, dep := range adj[svc] {
			if !targetSet[dep] {
				continue
			}
			dependents[dep] = append(dependents[dep], svc)
			inDegree[svc]++
		}
	}

	var ready []string
	for svc, deg := range inDegree {
		if deg == 0 {
			ready = append(ready, svc)
		}
	}
	sort.Strings(ready)

	order := make([]string, 0, len(targetSet))
	for len(ready) > 0 {
		cur := ready[0]
		ready = ready[1:]
		order = append(order, cur)
		for _, nxt := range dependents[cur] {
			inDegree[nxt]--
			if inDegree[nxt] == 0 {
				ready = append(ready, nxt)
				sort.Strings(ready)
			}
		}
	}

	if len(order) != len(targetSet) {
		cycle := findDependencyCycle(targetSet, adj)
		return nil, fmt.Errorf("dependency cycle detected: %s", strings.Join(cycle, " -> "))
	}
	return order, nil
}

// ShutdownOrder returns selected services in reverse dependency order so
// dependents stop before the dependencies they rely on.
func ShutdownOrder(project *types.Project, selected []string) ([]string, error) {
	up, err := StartupOrder(project, selected, false)
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(up)-1; i < j; i, j = i+1, j-1 {
		up[i], up[j] = up[j], up[i]
	}
	return up, nil
}

func serviceDependencies(project *types.Project) (map[string][]string, error) {
	adj := make(map[string][]string, len(project.Services))
	for name, svc := range project.Services {
		seen := make(map[string]bool)
		var deps []string
		addDep := func(dep string) {
			if !seen[dep] {
				seen[dep] = true
				deps = append(deps, dep)
			}
		}

		for depName, depCfg := range svc.DependsOn {
			targetSvc, ok := project.Services[depName]
			if !ok {
				if !depCfg.Required {
					continue
				}
				if _, disabled := project.DisabledServices[depName]; disabled {
					return nil, fmt.Errorf("service %q depends on %q, which is disabled by profiles", name, depName)
				}
				return nil, fmt.Errorf("service %q depends on unknown service %q", name, depName)
			}
			switch depCfg.Condition {
			case "", types.ServiceConditionStarted, types.ServiceConditionCompletedSuccessfully:
			case types.ServiceConditionHealthy:
				if targetSvc.HealthCheck == nil || targetSvc.HealthCheck.Disable || len(targetSvc.HealthCheck.Test) == 0 ||
					(len(targetSvc.HealthCheck.Test) == 1 && strings.EqualFold(targetSvc.HealthCheck.Test[0], "NONE")) {
					return nil, fmt.Errorf("service %q depends on %q with condition service_healthy, but %q defines no enabled healthcheck", name, depName, depName)
				}
			default:
				return nil, fmt.Errorf("service %q depends on %q with unsupported condition %q", name, depName, depCfg.Condition)
			}
			addDep(depName)
		}

		for _, rawLink := range svc.Links {
			target, _, _ := strings.Cut(rawLink, ":")
			target = strings.TrimPrefix(target, "/")
			if _, ok := project.Services[target]; !ok {
				return nil, fmt.Errorf("service %q links to unknown service %q", name, target)
			}
			addDep(target)
		}

		sort.Strings(deps)
		adj[name] = deps
	}
	return adj, nil
}

func findDependencyCycle(nodes map[string]bool, adj map[string][]string) []string {
	state := make(map[string]int, len(nodes)) // 0=unvisited, 1=visiting, 2=done
	var stack []string
	var cycle []string

	var names []string
	for n := range nodes {
		names = append(names, n)
	}
	sort.Strings(names)

	var dfs func(string) bool
	dfs = func(u string) bool {
		state[u] = 1
		stack = append(stack, u)
		for _, v := range adj[u] {
			if !nodes[v] {
				continue
			}
			if state[v] == 1 {
				idx := 0
				for i, s := range stack {
					if s == v {
						idx = i
						break
					}
				}
				cycle = append(append([]string(nil), stack[idx:]...), v)
				return true
			}
			if state[v] == 0 && dfs(v) {
				return true
			}
		}
		stack = stack[:len(stack)-1]
		state[u] = 2
		return false
	}

	for _, n := range names {
		if state[n] == 0 && dfs(n) {
			return cycle
		}
	}
	return nil
}

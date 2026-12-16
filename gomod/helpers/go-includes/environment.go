package main

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"
)

// Only directories with directives need a record. A bad test environment
// belongs to its package, so listing or running a sibling still works.
type executionEnv struct {
	Directory    string           `json:"directory"`
	Container    string           `json:"container"`
	Dependencies []serviceBinding `json:"dependencies"`
	Failure      string           `json:"failure"`
}

type serviceBinding struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

// executionEnvs reads the same comments as :include. The empty binding name
// denotes the container. A directory and name can have only one address.
func executionEnvs(directives []goDirective, operation string) []executionEnv {
	prefix := "go:" + operation + ":"
	type key struct{ dir, name string }
	type declaration struct{ address, position string }
	seen := map[key]declaration{}
	byDir := map[string]int{}
	envs := []executionEnv{}
	for _, d := range directives {
		name, _, _ := d.line()
		if name != prefix+"container" && name != prefix+"dependency" {
			continue
		}
		dir := path.Dir(d.filePath)
		i, ok := byDir[dir]
		if !ok {
			i = len(envs)
			byDir[dir] = i
			envs = append(envs, executionEnv{Directory: dir, Dependencies: []serviceBinding{}})
		}
		env := &envs[i]
		if env.Failure != "" {
			continue
		}
		binding, err := d.executionBinding(name)
		if err != nil {
			env.Failure = err.Error()
			continue
		}
		k := key{dir, binding.Name}
		if prev, found := seen[k]; found {
			if prev.address != binding.Address {
				label := "//" + name + " values"
				if binding.Name != "" {
					label = fmt.Sprintf("//%s binding %q", name, binding.Name)
				}
				env.Failure = fmt.Sprintf("%s: conflicting %s in directory %s: %q (at %s) and %q",
					d.position, label, dir, prev.address, prev.position, binding.Address)
			}
			continue
		}
		seen[k] = declaration{binding.Address, d.position}
		if binding.Name == "" {
			env.Container = binding.Address
		} else {
			env.Dependencies = append(env.Dependencies, binding)
		}
	}
	// A different declaration order must not change the container's identity.
	for _, env := range envs {
		slices.SortFunc(env.Dependencies, func(a, b serviceBinding) int { return strings.Compare(a.Name, b.Name) })
	}
	return envs
}

func (d goDirective) executionBinding(name string) (serviceBinding, error) {
	args, err := d.args()
	if err != nil {
		return serviceBinding{}, err
	}
	if strings.HasSuffix(name, ":container") {
		if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
			return serviceBinding{}, fmt.Errorf("%s: //%s requires one non-empty value", d.position, name)
		}
		return serviceBinding{Address: args[0]}, nil
	}
	if len(args) != 2 || args[0] == "" || args[1] == "" ||
		strings.IndexFunc(args[0], unicode.IsSpace) >= 0 || strings.IndexFunc(args[1], unicode.IsSpace) >= 0 {
		return serviceBinding{}, fmt.Errorf("%s: //%s requires a binding name and a service address", d.position, name)
	}
	return serviceBinding{Name: args[0], Address: args[1]}, nil
}

package reconciler

import (
	"fmt"
	"sort"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

// ChannelFile is the name of the file in the root of a channel that lists
// the releases and what they depend on.
const ChannelFile = "channel.yaml"

// ChannelRelease is one Helm release of a channel.
type ChannelRelease struct {
	// Name is the key in the channel file. It is also the directory of the
	// chart in the channel and the name of the Helm release.
	Name string
	// DependsOn are the releases that must be ready first.
	DependsOn []string
	// Namespace is where the chart is installed. Defaults to the name.
	Namespace string
}

// Channel is the list of releases that every cluster of a channel gets.
type Channel struct {
	// Revision of the channel, for logging.
	Revision string
	// Releases in an order in which dependencies come first.
	Releases []ChannelRelease
}

// channelEntry is the YAML of one release.
type channelEntry struct {
	DependsOn []string `json:"dependsOn"`
	Namespace string   `json:"namespace"`
}

// ParseChannel parses channel.yaml. dirs is the set of directories of the
// channel that hold a Helm chart; every release needs one. bootstrap is the
// release that creates the namespace for the Helm release records; it must
// exist, and every other release depends on it.
func ParseChannel(data []byte, dirs map[string]bool, bootstrap string) (*Channel, error) {
	var raw map[string]channelEntry
	if err := yaml.UnmarshalStrict(data, &raw); err != nil {
		return nil, fmt.Errorf("%s: %w", ChannelFile, err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("%s lists no releases", ChannelFile)
	}

	var problems []string
	if _, ok := raw[bootstrap]; !ok {
		problems = append(problems, fmt.Sprintf("the bootstrap release %q is not listed", bootstrap))
	}
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		e := raw[name]
		if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
			problems = append(problems, fmt.Sprintf("release %q is not a valid name: %v", name, errs))
		}
		if !dirs[name] {
			problems = append(problems, fmt.Sprintf("release %q has no chart directory (a directory %q with a Chart.yaml)", name, name))
		}
		if e.Namespace != "" {
			if errs := validation.IsDNS1123Label(e.Namespace); len(errs) > 0 {
				problems = append(problems, fmt.Sprintf("release %q: invalid namespace %q: %v", name, e.Namespace, errs))
			}
		}
		for _, dep := range e.DependsOn {
			if _, ok := raw[dep]; !ok {
				problems = append(problems, fmt.Sprintf("release %q depends on %q, which is not listed", name, dep))
			}
			if dep == name {
				problems = append(problems, fmt.Sprintf("release %q depends on itself", name))
			}
		}
		if name == bootstrap && len(e.DependsOn) > 0 {
			problems = append(problems, fmt.Sprintf("the bootstrap release %q must not depend on anything", bootstrap))
		}
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("%s: %s", ChannelFile, joinProblems(problems))
	}

	order, err := dependencyOrder(raw, names, bootstrap)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ChannelFile, err)
	}
	ch := &Channel{}
	for _, name := range order {
		e := raw[name]
		ns := e.Namespace
		if ns == "" {
			ns = name
		}
		ch.Releases = append(ch.Releases, ChannelRelease{Name: name, DependsOn: append([]string(nil), e.DependsOn...), Namespace: ns})
	}
	return ch, nil
}

// dependencyOrder returns the releases with dependencies first, otherwise in
// alphabetical order, and reports cycles. The bootstrap release is first.
func dependencyOrder(raw map[string]channelEntry, names []string, bootstrap string) ([]string, error) {
	const (
		visiting = 1
		done     = 2
	)
	state := map[string]int{}
	var order []string
	var visit func(name string, path []string) error
	visit = func(name string, path []string) error {
		switch state[name] {
		case done:
			return nil
		case visiting:
			return fmt.Errorf("dependency cycle: %s", joinPath(append(path, name)))
		}
		state[name] = visiting
		deps := append([]string(nil), raw[name].DependsOn...)
		sort.Strings(deps)
		for _, dep := range deps {
			if err := visit(dep, append(path, name)); err != nil {
				return err
			}
		}
		state[name] = done
		order = append(order, name)
		return nil
	}
	if err := visit(bootstrap, nil); err != nil {
		return nil, err
	}
	for _, name := range names {
		if err := visit(name, nil); err != nil {
			return nil, err
		}
	}
	return order, nil
}

func joinProblems(p []string) string {
	out := ""
	for i, s := range p {
		if i > 0 {
			out += "; "
		}
		out += s
	}
	return out
}

func joinPath(p []string) string {
	out := ""
	for i, s := range p {
		if i > 0 {
			out += " -> "
		}
		out += s
	}
	return out
}

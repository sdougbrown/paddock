package config

import (
	"errors"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

var versionText = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._*+<>=~^ -]{0,127}$`)
var resolvedVersion = regexp.MustCompile(`^[0-9][A-Za-z0-9._+-]{0,127}$`)
var toolName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// LockedTool identifies a target artifact without consulting mise or a source.
type LockedTool struct{ Name, Requested, Locked, Checksum, URL, Bin string }

type miseDocument struct {
	Tools map[string]any `toml:"tools"`
}

func (p *miseDocument) validate() error {
	if len(p.Tools) == 0 {
		return errors.New("tools: at least one declarative tool is required")
	}
	return nil
}

type lockTool struct {
	Version    string                  `toml:"version"`
	Backend    string                  `toml:"backend"`
	Specifiers []string                `toml:"specifiers"`
	Platforms  map[string]lockArtifact `toml:"-"`
}

// v3 stores target entries as literal keys (e.g. "platforms.linux-x64").
type lockDocument struct {
	Version int                         `toml:"lockfile_version"`
	Tools   map[string][]map[string]any `toml:"tools"`
}

func (p *lockDocument) validate() error {
	if p.Version != 3 {
		return errors.New("lockfile_version: expected 3")
	}
	return nil
}

type lockArtifact struct{ checksum, url string }

// DecodeMise with no target validates the documents for inspection only.
func DecodeMise(name string, data, lock []byte, target string, hosts []string) ([]LockedTool, error) {
	var requested miseDocument
	if err := decodeProject(name, data, &requested); err != nil {
		return nil, err
	}
	var locked lockDocument
	if err := decodeProject("mise.lock", lock, &locked); err != nil {
		return nil, err
	}
	if len(locked.Tools) != len(requested.Tools) {
		return nil, errors.New("mise.lock: requested tools and lock entries differ; regenerate the lock outside Paddock")
	}
	var tools []LockedTool
	for _, name := range slices.Sorted(maps.Keys(requested.Tools)) {
		suffix, http := strings.CutPrefix(name, "http:")
		if !toolName.MatchString(suffix) || (!http && name != "node" && name != "java") {
			return nil, errors.New("mise: unsupported tool or backend")
		}
		fields, tabular := requested.Tools[name].(map[string]any)
		var version, manifestURL, manifestSHA, bin string
		if tabular {
			for key, value := range fields {
				text, ok := value.(string)
				if !ok {
					return nil, errors.New("mise: tool options must be strings")
				}
				switch key {
				case "version":
					version = text
				case "url":
					if !http || text == "" {
						return nil, errors.New("mise: invalid URL option")
					}
					manifestURL = text
				case "checksum":
					if !http || !ValidDigest(text) {
						return nil, errors.New("mise: invalid checksum option")
					}
					manifestSHA = text
				case "bin":
					if !http || !toolName.MatchString(text) {
						return nil, errors.New("mise: expected a portable bin name")
					}
					bin = text
				default:
					return nil, errors.New("mise: unsupported tool option")
				}
			}
		} else {
			version, _ = requested.Tools[name].(string)
		}
		if !versionText.MatchString(version) {
			return nil, errors.New("mise: expected a declarative version specifier")
		}
		entries := locked.Tools[name]
		if len(entries) != 1 {
			return nil, errors.New("mise.lock: missing or ambiguous lock entry")
		}
		item, err := decodeLockTool(entries[0])
		if err != nil {
			return nil, err
		}
		if item.Backend != name || len(item.Specifiers) != 1 || item.Specifiers[0] != version {
			return nil, errors.New("mise.lock: stale backend or specifier; regenerate the lock outside Paddock")
		}
		if target == "" {
			if http && manifestURL == "" {
				return nil, errors.New("mise.lock: manifest and lock HTTP URLs must both be present and identical")
			}
			tools = append(tools, LockedTool{Name: name, Requested: version, Locked: item.Version})
			continue
		}
		artifact, ok := item.Platforms[target]
		if !ok {
			return nil, errors.New("mise.lock: missing matching target entry; regenerate the lock outside Paddock")
		}
		if !ValidDigest(artifact.checksum) || (manifestSHA != "" && manifestSHA != artifact.checksum) {
			return nil, errors.New("mise.lock: matching target requires a valid, matching SHA-256 checksum")
		}
		if http && (manifestURL == "" || manifestURL != artifact.url) {
			return nil, errors.New("mise.lock: manifest and lock HTTP URLs must both be present and identical")
		}
		if err := checkSource(artifact, hosts); err != nil {
			return nil, err
		}
		tools = append(tools, LockedTool{name, version, item.Version, artifact.checksum, artifact.url, bin})
	}
	return tools, nil
}

func decodeLockTool(fields map[string]any) (lockTool, error) {
	item := lockTool{Platforms: map[string]lockArtifact{}}
	for key, value := range fields {
		switch key {
		case "version":
			item.Version, _ = value.(string)
		case "backend":
			item.Backend, _ = value.(string)
		case "specifiers":
			list, ok := value.([]any)
			if !ok {
				return item, errors.New("mise.lock: invalid specifiers")
			}
			for _, v := range list {
				text, ok := v.(string)
				if !ok {
					return item, errors.New("mise.lock: invalid specifier")
				}
				item.Specifiers = append(item.Specifiers, text)
			}
		default:
			target, ok := strings.CutPrefix(key, "platforms.")
			table, tableOK := value.(map[string]any)
			if !ok || !toolName.MatchString(target) || !tableOK {
				return item, errors.New("mise.lock: unsupported lock field")
			}
			var a lockArtifact
			for key, value := range table {
				text, ok := value.(string)
				if !ok || text == "" {
					return item, errors.New("mise.lock: invalid artifact field")
				}
				switch key {
				case "checksum":
					a.checksum = text
				case "url":
					a.url = text
				default:
					return item, errors.New("mise.lock: unsupported platform field")
				}
			}
			item.Platforms[target] = a
		}
	}
	if !resolvedVersion.MatchString(item.Version) || item.Backend == "" {
		return item, errors.New("mise.lock: expected a concrete version and backend")
	}
	return item, nil
}

func checkSource(a lockArtifact, hosts []string) error {
	if a.url == "file:///paddock/prep/source/"+strings.TrimPrefix(a.checksum, "sha256:") {
		return nil
	}
	u, err := url.Parse(a.url)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(a.url, "#") || u.Host != u.Hostname() || !slices.Contains(hosts, u.Hostname()) {
		return errors.New("mise.lock: source is not a pinned offline file or an authorized HTTPS host")
	}
	return nil
}

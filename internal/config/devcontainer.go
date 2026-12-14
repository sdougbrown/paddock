package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/sdougbrown/paddock/internal/envname"
	"github.com/sdougbrown/paddock/internal/imgtag"
)

// The devcontainer manifest paddock reads when a workspace has no paddock.toml.
// The nested path is tried first, as the devcontainer tooling does.
const (
	DevcontainerFile     = ".devcontainer/devcontainer.json"
	DevcontainerRootFile = ".devcontainer.json"
)

// devcontainerRefused are the properties that reach the host or widen the
// container beyond what paddock's trust rules allow for a repository manifest.
// Listing one is an error, so a repository cannot escalate by adding it.
var devcontainerRefused = map[string]bool{
	"privileged":        true,
	"capAdd":            true,
	"securityOpt":       true,
	"runArgs":           true,
	"mounts":            true,
	"initializeCommand": true,
	"workspaceMount":    true,
	"features":          true,
}

// devcontainerIgnored are the properties that only drive editor behavior, or
// run commands inside the container, where paddock already treats the agent as
// untrusted. They are accepted and have no effect, so ordinary repository
// devcontainer files load without edits.
var devcontainerIgnored = map[string]bool{
	"name":                 true,
	"customizations":       true,
	"extensions":           true,
	"settings":             true,
	"forwardPorts":         true,
	"portsAttributes":      true,
	"otherPortsAttributes": true,
	"appPort":              true,
	"remoteUser":           true,
	"containerUser":        true,
	"userEnvProbe":         true,
	"workspaceFolder":      true,
	"shutdownAction":       true,
	"overrideCommand":      true,
	"init":                 true,
	"waitFor":              true,
	"hostRequirements":     true,
	"onCreateCommand":      true,
	"updateContentCommand": true,
	"postStartCommand":     true,
	"postAttachCommand":    true,
}

// ProjectBuild is a devcontainer build block: the Dockerfile and context the
// embedded paddock/base layer is built on.
type ProjectBuild struct {
	// Dockerfile and Context are absolute host paths.
	Dockerfile, Context string
	// Ref and ContextRef are workspace-relative paths, for messages.
	Ref, ContextRef string
	// Digest hashes the Dockerfile bytes and the context tree, so approving a
	// project binds the bytes that build its image.
	Digest string
}

// loadDevcontainer turns the devcontainer.json bytes at name into a Project.
// Every property outside the consumed, refused, and ignored sets is an error.
func loadDevcontainer(root *os.Root, ws, name string, data []byte) (*Project, error) {
	clean, err := stripJSONC(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(clean, &raw); err != nil {
		return nil, fmt.Errorf("%s:%w", name, jsonError(clean, err))
	}
	if raw["image"] != nil && raw["build"] != nil {
		return nil, fmt.Errorf("%s: build and image cannot be combined; paddock tags the images it builds", name)
	}
	p := &Project{Manifest: data, ManifestPath: name}
	for _, key := range sortedRawKeys(raw) {
		value := raw[key]
		switch key {
		case "image":
			image, err := jsonString(name, key, value)
			if err != nil {
				return nil, err
			}
			if err := checkImageRef(name, key, image); err != nil {
				return nil, err
			}
			p.BaseImage = image
		case "build":
			if p.Build, err = parseDevcontainerBuild(root, ws, name, value); err != nil {
				return nil, err
			}
		case "postCreateCommand":
			if p.Setup.Command, err = parsePostCreateCommand(name, value); err != nil {
				return nil, err
			}
		case "containerEnv", "remoteEnv":
			env, err := parseDevcontainerEnv(name, key, value)
			if err != nil {
				return nil, err
			}
			for _, n := range slices.Sorted(maps.Keys(env)) {
				if _, dup := p.Env[n]; dup {
					return nil, fmt.Errorf("%s: env.%s is set by both containerEnv and remoteEnv", name, n)
				}
				if p.Env == nil {
					p.Env = map[string]string{}
				}
				p.Env[n] = env[n]
			}
		default:
			if devcontainerRefused[key] {
				return nil, fmt.Errorf("%s: %q is not allowed by paddock trust rules", name, key)
			}
			if !devcontainerIgnored[key] {
				return nil, fmt.Errorf("%s: unknown key %q: not part of the devcontainer.json subset paddock consumes", name, key)
			}
		}
	}
	if err := p.validateCommon(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return p, nil
}

func sortedRawKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// jsonString decodes a JSON string value, naming the file and key.
func jsonString(file, key string, raw json.RawMessage) (string, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("%s: %s: %w", file, key, err)
	}
	return s, nil
}

// parsePostCreateCommand maps the two command forms paddock runs: a string,
// run with sh -c, and an argv array, run as given. The object form needs a
// shell paddock does not model, so it is refused.
func parsePostCreateCommand(file string, raw json.RawMessage) ([]string, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if err := checkNoInterpolation(file, "postCreateCommand", s); err != nil {
			return nil, err
		}
		if strings.TrimSpace(s) == "" {
			return nil, nil
		}
		return []string{"sh", "-c", s}, nil
	}
	var argv []string
	if err := json.Unmarshal(raw, &argv); err != nil {
		return nil, fmt.Errorf("%s: postCreateCommand: only a string or an array of strings is supported", file)
	}
	if len(argv) == 0 {
		return nil, nil
	}
	for i, arg := range argv {
		if arg == "" {
			return nil, fmt.Errorf("%s: postCreateCommand[%d]: empty argument", file, i)
		}
		if err := checkNoInterpolation(file, fmt.Sprintf("postCreateCommand[%d]", i), arg); err != nil {
			return nil, err
		}
	}
	return argv, nil
}

// parseDevcontainerEnv decodes a literal environment map. Value sources and
// interpolation are refused: the first would read host state at launch, the
// second would let an untrusted repository name the host variable to read.
func parseDevcontainerEnv(file, key string, raw json.RawMessage) (map[string]string, error) {
	var env map[string]string
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("%s: %s: expected an object of literal strings: %w", file, key, err)
	}
	for _, name := range slices.Sorted(maps.Keys(env)) {
		if !envname.Valid(name) {
			return nil, fmt.Errorf("%s: %s.%s: invalid variable name", file, key, name)
		}
		v := env[name]
		if strings.HasPrefix(v, "file:") || strings.HasPrefix(v, "env:") {
			return nil, fmt.Errorf("%s: %s.%s: paddock projects may only set literal env values, not a file: or env: source", file, key, name)
		}
		if err := checkNoInterpolation(file, key+"."+name, v); err != nil {
			return nil, err
		}
	}
	if env == nil {
		env = map[string]string{}
	}
	return env, nil
}

// checkNoInterpolation refuses devcontainer ${...} substitution, which reads
// the host environment (localEnv) or the container's, and so would let a
// repository read host secrets.
func checkNoInterpolation(file, key, value string) error {
	if i := strings.Index(value, "${"); i >= 0 {
		end := strings.IndexByte(value[i:], '}')
		token := value[i:]
		if end >= 0 {
			token = value[i : i+end+1]
		}
		return fmt.Errorf("%s: %s: %s interpolation is not supported", file, key, token)
	}
	return nil
}

// checkImageRef validates an image reference that becomes the FROM of the
// embedded paddock/base layer.
func checkImageRef(file, key, image string) error {
	if image == "" {
		return fmt.Errorf("%s: %s: empty image reference", file, key)
	}
	if strings.ContainsAny(image, " \t\r\n\x00$") || strings.IndexFunc(image, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return fmt.Errorf("%s: %s: %q is not a clean image reference", file, key, image)
	}
	return nil
}

// parseDevcontainerBuild reads build.dockerfile and build.context, both
// relative to the devcontainer.json file, and hashes what they contain.
// Other build properties change the image in ways paddock does not model, so
// they are refused rather than silently ignored.
func parseDevcontainerBuild(root *os.Root, ws, name string, raw json.RawMessage) (*ProjectBuild, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("%s: build: expected an object: %w", name, err)
	}
	for _, key := range sortedRawKeys(obj) {
		if key != "dockerfile" && key != "context" {
			return nil, fmt.Errorf("%s: build.%s is not supported: paddock builds from build.dockerfile and build.context only", name, key)
		}
	}
	var dockerfile, context string
	for _, key := range []string{"dockerfile", "context"} {
		if obj[key] == nil {
			continue
		}
		s, err := jsonString(name, "build."+key, obj[key])
		if err != nil {
			return nil, err
		}
		if key == "dockerfile" {
			dockerfile = s
		} else {
			context = s
		}
	}
	if dockerfile == "" {
		return nil, fmt.Errorf("%s: build.dockerfile is required", name)
	}
	ref, err := devcontainerPath(name, "build.dockerfile", dockerfile, false)
	if err != nil {
		return nil, err
	}
	if context == "" {
		context = filepath.Dir(filepath.FromSlash(dockerfile))
	}
	ctxRef, err := devcontainerPath(name, "build.context", context, true)
	if err != nil {
		return nil, err
	}
	df, err := readRootFile(root, ref)
	if err != nil {
		return nil, fmt.Errorf("%s: build.dockerfile: %w", name, err)
	}
	if st, err := root.Stat(ctxRef); err != nil {
		return nil, fmt.Errorf("%s: build.context: %w", name, err)
	} else if !st.IsDir() {
		return nil, fmt.Errorf("%s: build.context: %s must be a directory", name, ctxRef)
	}
	abs := func(rel string) string { return filepath.Join(ws, filepath.FromSlash(rel)) }
	digest, err := imgtag.Hash(df, abs(ctxRef), "")
	if err != nil {
		return nil, fmt.Errorf("%s: build: %w", name, err)
	}
	return &ProjectBuild{Dockerfile: abs(ref), Context: abs(ctxRef), Ref: ref, ContextRef: ctxRef, Digest: digest}, nil
}

// devcontainerPath resolves a path a devcontainer file names against that
// file's own directory and requires it to stay inside the workspace.
func devcontainerPath(file, key, value string, allowRoot bool) (string, error) {
	if value == "" {
		return "", fmt.Errorf("%s: %s: empty path", file, key)
	}
	if filepath.IsAbs(value) {
		return "", fmt.Errorf("%s: %s: %q must be relative to the workspace", file, key, value)
	}
	rel := filepath.ToSlash(filepath.Clean(filepath.Join(filepath.Dir(file), filepath.FromSlash(value))))
	if rel == ".." || strings.HasPrefix(rel, "../") || (!allowRoot && rel == ".") {
		return "", fmt.Errorf("%s: %s: %q escapes the workspace", file, key, value)
	}
	return rel, nil
}

// stripJSONC removes // and /* */ comments and trailing commas, the two
// extensions devcontainer files use, while leaving string literals intact.
// Comment and comma bytes become spaces and newlines are kept, so a decode
// error's offset still names the right line of the original file.
func stripJSONC(data []byte) ([]byte, error) {
	out := bytes.Clone(data)
	inString := false
	for i := 0; i < len(out); i++ {
		c := out[i]
		if inString {
			switch c {
			case '\\':
				i++
			case '"':
				inString = false
			}
			continue
		}
		switch {
		case c == '"':
			inString = true
		case c == '/' && i+1 < len(out) && out[i+1] == '/':
			for ; i < len(out) && out[i] != '\n'; i++ {
				out[i] = ' '
			}
		case c == '/' && i+1 < len(out) && out[i+1] == '*':
			end := bytes.Index(out[i+2:], []byte("*/"))
			if end < 0 {
				return nil, fmt.Errorf("unterminated /* comment")
			}
			for j := i; j < i+2+end+2; j++ {
				if out[j] != '\n' {
					out[j] = ' '
				}
			}
			i += 2 + end + 1
		}
	}
	return stripTrailingCommas(out), nil
}

// stripTrailingCommas replaces a comma that only precedes whitespace and a
// closing brace or bracket, outside string literals, with a space.
func stripTrailingCommas(data []byte) []byte {
	inString := false
	for i := 0; i < len(data); i++ {
		switch c := data[i]; {
		case inString:
			switch c {
			case '\\':
				i++
			case '"':
				inString = false
			}
		case c == '"':
			inString = true
		case c == ',':
			j := i + 1
			for j < len(data) && (data[j] == ' ' || data[j] == '\t' || data[j] == '\r' || data[j] == '\n') {
				j++
			}
			if j < len(data) && (data[j] == '}' || data[j] == ']') {
				data[i] = ' '
			}
		}
	}
	return data
}

// jsonError adds the line and column of a syntax error, which stays accurate
// because stripping preserves offsets.
func jsonError(clean []byte, err error) error {
	var se *json.SyntaxError
	if !errors.As(err, &se) {
		return err
	}
	row, col := 1, 1
	for _, b := range clean[:min(int(se.Offset), len(clean))] {
		if b == '\n' {
			row, col = row+1, 1
		} else {
			col++
		}
	}
	return fmt.Errorf("%d:%d: %w", row, col-1, err)
}

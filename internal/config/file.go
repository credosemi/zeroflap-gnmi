package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"go.yaml.in/yaml/v3"
)

// DataDirName is the folder, in the working directory zf-gnmi is started
// from, that holds its own files: the config file, and by default the state
// store. Keeping them in one folder lets an operator carry a switch's
// configuration to another by copying it. Under systemd the unit's
// WorkingDirectory picks it.
const DataDirName = "zf-gnmi-data"

// StateFileName is the state store's default name inside DataDirName.
const StateFileName = "state.db"

// ConfigFileName is the config file's name inside DataDirName.
const ConfigFileName = "config.yaml"

// loadDeps is what load needs from the host, so tests can point the working
// directory at a temp dir, fake the effective uid and capture -h output.
type loadDeps struct {
	workDir  func() (string, error)
	hostname func() (string, error) // the default dial-out target ID
	euid     int
	stderr   io.Writer
}

func defaultDeps() loadDeps {
	return loadDeps{workDir: os.Getwd, hostname: os.Hostname, euid: os.Geteuid(), stderr: os.Stderr}
}

// resolveIn makes a relative path absolute against dir, so a path setting
// written relative to the config file keeps pointing inside its folder however
// the folder is moved; an absolute path is returned unchanged.
func resolveIn(dir, path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(dir, path)
}

// readConfigFile loads the config file at p. It returns "" and no values when
// there is none. A file that exists but cannot be opened, fails the ownership
// check, or does not parse is an error, so a broken config stops startup rather
// than being silently skipped.
func readConfigFile(p string, euid int) (path string, values map[string]string, err error) {
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, fmt.Errorf("config file %s: %w", p, err)
	}
	defer f.Close()
	// Check the opened file, not the path, so it cannot be swapped between the
	// check and the read.
	info, err := f.Stat()
	if err != nil {
		return "", nil, fmt.Errorf("config file %s: %w", p, err)
	}
	if err := checkOwnership(info, euid); err != nil {
		return "", nil, fmt.Errorf("config file %s: %w", p, err)
	}
	values, err = parseConfigFile(f)
	if err != nil {
		return "", nil, fmt.Errorf("config file %s: %w", p, err)
	}
	return p, values, nil
}

// checkOwnership refuses a config file another user could have written: it must
// be owned by root or by us, and not be group- or world-writable. The file can
// name binaries the daemon executes (mlxreg-bin, cmisreg-python, eos-cli),
// usually as root, so a file a non-root user can edit would let them run code as
// root.
func checkOwnership(info fs.FileInfo, euid int) error {
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("refusing to load: writable by group or others (mode %04o); chmod go-w", info.Mode().Perm())
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if uid := int(st.Uid); uid != 0 && uid != euid {
		return fmt.Errorf("refusing to load: owned by uid %d, want root or uid %d", uid, euid)
	}
	return nil
}

// parseConfigFile decodes a flat YAML mapping of flag name to value. Each value
// is kept as its raw scalar text and later goes through the flag's own parser,
// so YAML's type coercion never applies (off and 0-63 stay strings). A sequence
// of scalars is joined with commas, the form the list flags take. An empty file
// has no settings.
func parseConfigFile(r io.Reader) (map[string]string, error) {
	var doc yaml.Node
	if err := yaml.NewDecoder(r).Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	root := &doc
	if root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
		root = root.Content[0]
	}
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("line %d: want a mapping of setting: value", root.Line)
	}
	out := make(map[string]string, len(root.Content)/2)
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		if k.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("line %d: setting name must be a plain key", k.Line)
		}
		if _, dup := out[k.Value]; dup {
			return nil, fmt.Errorf("line %d: %s is set more than once", k.Line, k.Value)
		}
		val, err := scalarValue(v)
		if err != nil {
			return nil, fmt.Errorf("line %d: %s: %w", v.Line, k.Value, err)
		}
		out[k.Value] = val
	}
	return out, nil
}

// scalarValue renders a setting's value as flag text: a scalar as written, or a
// sequence of scalars joined with commas.
func scalarValue(n *yaml.Node) (string, error) {
	switch n.Kind {
	case yaml.ScalarNode:
		return n.Value, nil
	case yaml.SequenceNode:
		parts := make([]string, 0, len(n.Content))
		for _, item := range n.Content {
			if item.Kind != yaml.ScalarNode {
				return "", errors.New("list items must be plain values")
			}
			parts = append(parts, item.Value)
		}
		return strings.Join(parts, ","), nil
	default:
		return "", errors.New("want a value or a list of values, not a nested mapping")
	}
}

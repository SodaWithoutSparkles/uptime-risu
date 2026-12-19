package cli

import (
	"fmt"
	"path/filepath"
	"strings"
)

// Configuration and state directory discovery (cli.md "Configuration
// discovery"). Both orders are cli.md's, first match wins.

// DefaultDataDir is the daemon state directory when neither --data nor
// $RISU_DATA says otherwise (cli.md).
const DefaultDataDir = "/var/lib/risu"

// etcConfig is the last candidate of the configuration discovery order.
const etcConfig = "/etc/risu/risu.yaml"

// configSearchOrder is the order cli.md fixes, written as cli.md names the
// candidates. It is printed when no configuration is found, because "no
// configuration" is only actionable next to the list that was searched.
var configSearchOrder = []string{"--config PATH", "$RISU_CONFIG", "$PWD/risu.yaml", "$PWD/risu.yml", etcConfig}

// discoverConfig resolves the configuration path in cli.md's order: --config,
// $RISU_CONFIG, $PWD/risu.yaml, $PWD/risu.yml, /etc/risu/risu.yaml.
//
// An explicit --config and an explicit $RISU_CONFIG are honoured as given even
// when nothing is there: the loader reports a path that does not exist far
// better than a silent fall-through to some other configuration would (§4.2).
// Only the ambient candidates have to exist to match.
func (e env) discoverConfig(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if fromEnv := e.getenv("RISU_CONFIG"); fromEnv != "" {
		return fromEnv, nil
	}
	if cwd, err := e.getwd(); err == nil {
		// A working directory that cannot be resolved contributes no
		// candidates; the remaining ones still apply.
		for _, name := range []string{"risu.yaml", "risu.yml"} {
			path := filepath.Join(cwd, name)
			if e.isFile(path) {
				return path, nil
			}
		}
	}
	if e.isFile(etcConfig) {
		return etcConfig, nil
	}
	return "", fmt.Errorf("no configuration file found; searched %s", strings.Join(configSearchOrder, ", "))
}

// isFile reports whether path is an existing non-directory. The ambient
// discovery candidates are file names (cli.md), so a directory of that name is
// not a match; --config may still name a configuration directory, which the
// loader accepts (§2.3).
func (e env) isFile(path string) bool {
	info, err := e.stat(path)
	return err == nil && !info.IsDir()
}

// dataDir resolves the daemon state directory: --data, then $RISU_DATA, then
// /var/lib/risu (cli.md "Configuration discovery").
func (e env) dataDir(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if fromEnv := e.getenv("RISU_DATA"); fromEnv != "" {
		return fromEnv
	}
	return DefaultDataDir
}

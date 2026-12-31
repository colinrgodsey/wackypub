package agent

import (
	"bufio"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// NUL cannot occur in a process environment value, so it is safe as an internal unset marker.
const dotEnvUnsetValue = "\x00"

// ParseDotEnv reads a .env file from the specified path and returns a key-value map.
// If the file does not exist, it returns an empty map and a nil error. An unset key is
// represented by dotEnvUnsetValue so it remains distinct from KEY=.
func ParseDotEnv(dotenvPath string) (map[string]string, error) {
	data, err := os.ReadFile(dotenvPath)
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]string), nil
		}
		return nil, err
	}

	result := make(map[string]string)
	scanner := bufio.NewScanner(bytes.NewReader(data))

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// Handle optional export keyword
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(line[7:])
		}

		if keys, ok := parseDotEnvUnsetKeys(line); ok {
			for _, key := range keys {
				result[key] = dotEnvUnsetValue
			}
			continue
		}

		idx := strings.Index(line, "=")
		if idx == -1 {
			continue
		}

		key := strings.TrimSpace(line[:idx])
		val := strings.TrimSpace(line[idx+1:])

		if key == "" {
			continue
		}

		val = parseDotEnvValue(val)
		if strings.ContainsRune(val, '\x00') {
			return nil, errors.New("dotenv value contains NUL")
		}
		result[key] = val
	}

	if err := scanner.Err(); err != nil {
		return nil, err
	}

	return result, nil
}

func parseDotEnvUnsetKeys(line string) ([]string, bool) {
	const keyword = "unset"
	if len(line) <= len(keyword) || !strings.HasPrefix(line, keyword) {
		return nil, false
	}
	if line[len(keyword)] != ' ' && line[len(keyword)] != '\t' {
		return nil, false
	}
	rest := strings.TrimSpace(line[len(keyword):])
	if commentIdx := strings.Index(rest, " #"); commentIdx != -1 {
		rest = rest[:commentIdx]
	} else if commentIdx := strings.Index(rest, "\t#"); commentIdx != -1 {
		rest = rest[:commentIdx]
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return nil, false
	}
	keys := make([]string, 0, len(fields))
	for _, field := range fields {
		if strings.HasPrefix(field, "-") || !isDotEnvIdentifier(field) {
			return nil, false
		}
		keys = append(keys, field)
	}
	return keys, true
}

func isDotEnvIdentifier(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || i > 0 && c >= '0' && c <= '9' {
			continue
		}
		return false
	}
	return true
}

func parseDotEnvValue(val string) string {
	if len(val) >= 2 && strings.HasPrefix(val, "\"") && strings.HasSuffix(val, "\"") {
		unquoted, err := strconv.Unquote(val)
		if err == nil {
			return unquoted
		}
		return val[1 : len(val)-1]
	}

	if len(val) >= 2 && strings.HasPrefix(val, "'") && strings.HasSuffix(val, "'") {
		return val[1 : len(val)-1]
	}

	// Strip inline comment for unquoted values if space precedes '#'
	if commentIdx := strings.Index(val, " #"); commentIdx != -1 {
		val = strings.TrimSpace(val[:commentIdx])
	} else if commentIdx := strings.Index(val, "\t#"); commentIdx != -1 {
		val = strings.TrimSpace(val[:commentIdx])
	}

	return val
}

// FindWorkspaceRootDir walks up from startDir looking for WACKYPUB_ROOT marker file.
// If not found, falls back to startDir's parent directory.
func FindWorkspaceRootDir(startDir string) string {
	if startDir == "" {
		return ""
	}
	clean := filepath.Clean(startDir)
	dir := clean
	for {
		if pathExists(filepath.Join(dir, RootMarkerFile)) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return filepath.Dir(clean)
}

func isDotEnvLockedName(name string) bool {
	return isHarnessLockedEnvName(name) || name == WackyprocSupervisedEnvVar
}

func mergeDotEnv(dst, src map[string]string) {
	for key, value := range src {
		if isDotEnvLockedName(key) {
			continue
		}
		dst[key] = value
	}
}

// LoadAgentDotEnv loads workspace root .env (<ws_dir>/.env) followed by per-agent .env
// (<agentDir>/.env) without modifying the process environment. The last operation for a key wins.
func LoadAgentDotEnv(agentDir string) (map[string]string, error) {
	result := make(map[string]string)
	if agentDir == "" {
		return result, nil
	}

	wsDir := FindWorkspaceRootDir(agentDir)
	if wsDir != "" && wsDir != agentDir {
		rootEnv, err := ParseDotEnv(filepath.Join(wsDir, ".env"))
		if err != nil {
			return nil, err
		}
		mergeDotEnv(result, rootEnv)
	}

	agentEnv, err := ParseDotEnv(filepath.Join(agentDir, ".env"))
	if err != nil {
		return nil, err
	}
	mergeDotEnv(result, agentEnv)
	return result, nil
}

func envValueWithOverlays(overlays []map[string]string, key string) string {
	if isDotEnvLockedName(key) {
		return os.Getenv(key)
	}
	for i := len(overlays) - 1; i >= 0; i-- {
		if value, ok := overlays[i][key]; ok {
			if value == dotEnvUnsetValue {
				return ""
			}
			return value
		}
	}
	return os.Getenv(key)
}

func expandEnvWithOverlays(data string, overlays ...map[string]string) string {
	return os.Expand(data, func(key string) string {
		return envValueWithOverlays(overlays, key)
	})
}

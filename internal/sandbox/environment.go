package sandbox

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Environment policy. The sandbox never inherits a host environment: every
// variable is either a fixed default or explicitly requested by the spec, and
// only these keys are permitted. An unknown key is a policy violation because
// it can silently change build behavior, inject credentials, or redirect a
// toolchain outside the container.
const (
	envPath           = "PATH"
	envHome           = "HOME"
	envTmpDir         = "TMPDIR"
	envLang           = "LANG"
	envLCAll          = "LC_ALL"
	envGoCache        = "GOCACHE"
	envGoModCache     = "GOMODCACHE"
	envGoPath         = "GOPATH"
	envGoToolchain    = "GOTOOLCHAIN"
	envPipCacheDir    = "PIP_CACHE_DIR"
	maxEnvKeyLength   = 128
	maxEnvValueLength = 1024
	maxLocaleLength   = 64
)

// allowedEnvironmentKeys is the complete environment allowlist.
var allowedEnvironmentKeys = []string{
	envPath,
	envHome,
	envTmpDir,
	envLang,
	envLCAll,
	envGoCache,
	envGoModCache,
	envGoPath,
	envGoToolchain,
	envPipCacheDir,
}

// requiredEnvironmentKeys are applied when the spec does not override them with
// a permitted value.
var requiredEnvironmentKeys = map[string]string{
	envPath:        "/usr/local/bin:/usr/bin:/bin:/usr/local/go/bin",
	envHome:        containerScratchPath + "/home",
	envTmpDir:      containerTempPath,
	envGoToolchain: "local",
}

// allowedPathComponents are the only PATH components the sandbox accepts, so a
// spec cannot prepend a directory that shadows the pinned toolchain.
var allowedPathComponents = []string{
	"/usr/local/bin",
	"/usr/bin",
	"/bin",
	"/usr/local/sbin",
	"/usr/sbin",
	"/sbin",
	"/usr/local/go/bin",
}

// envKeyPattern accepts only ASCII letters, digits, and underscores, which
// excludes separators, control characters, and non-ASCII injection.
var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// compileEnvironment merges fixed defaults with the requested environment and
// returns deterministic KEY=value entries sorted by key. os.Environ is never
// read: a host variable can only reach the container if the spec asks for a
// permitted key with a permitted value.
func compileEnvironment(values map[string]string) ([]string, error) {
	requestedKeys := make([]string, 0, len(values))
	for key := range values {
		requestedKeys = append(requestedKeys, key)
	}
	slices.Sort(requestedKeys)

	merged := make(map[string]string, len(requiredEnvironmentKeys)+len(values))
	for key, value := range requiredEnvironmentKeys {
		merged[key] = value
	}
	for _, key := range requestedKeys {
		if err := validateEnvironmentKey(key); err != nil {
			return nil, err
		}
		if err := validateEnvironmentValue(key, values[key]); err != nil {
			return nil, err
		}
		merged[key] = values[key]
	}

	compiledKeys := make([]string, 0, len(merged))
	for key := range merged {
		compiledKeys = append(compiledKeys, key)
	}
	slices.Sort(compiledKeys)

	environment := make([]string, 0, len(merged))
	for _, key := range compiledKeys {
		environment = append(environment, key+"="+merged[key])
	}
	return environment, nil
}

func validateEnvironmentKey(key string) error {
	if key == "" {
		return errors.New("environment key must not be empty")
	}
	if utf8.RuneCountInString(key) > maxEnvKeyLength {
		return fmt.Errorf("environment key %q must not exceed %d characters", key, maxEnvKeyLength)
	}
	if !envKeyPattern.MatchString(key) {
		return fmt.Errorf("environment key %q must use ASCII letters, digits, and underscores", key)
	}
	if !slices.Contains(allowedEnvironmentKeys, key) {
		return fmt.Errorf("environment key %q is not permitted", key)
	}
	return nil
}

// validateEnvironmentValue rejects empty values and control characters first,
// then applies the key-specific rule. Error text names the key but never the
// value, so an invalid value cannot be echoed into logs or reports.
func validateEnvironmentValue(key, value string) error {
	if value == "" {
		return fmt.Errorf("environment value for %s must not be empty", key)
	}
	if utf8.RuneCountInString(value) > maxEnvValueLength {
		return fmt.Errorf("environment value for %s must not exceed %d characters", key, maxEnvValueLength)
	}
	if err := requireNoControlCharacters("environment value for "+key, value); err != nil {
		return err
	}

	switch key {
	case envPath:
		return validateEnvironmentPathList(key, value)
	case envHome, envTmpDir, envGoCache, envGoModCache, envGoPath, envPipCacheDir:
		return validateWritableEnvironmentPath(key, value)
	case envGoToolchain:
		if value != "local" {
			return fmt.Errorf("environment value for %s must be exactly \"local\"", key)
		}
		return nil
	default:
		return validateLocaleValue(key, value)
	}
}

// validateEnvironmentPathList requires an ordered, non-empty list of absolute
// cleaned components drawn only from the fixed allowlist.
func validateEnvironmentPathList(key, value string) error {
	components := strings.Split(value, ":")
	if len(components) == 0 {
		return fmt.Errorf("environment value for %s must list at least one path component", key)
	}
	for _, component := range components {
		if component == "" {
			return fmt.Errorf("environment value for %s must not contain empty path components", key)
		}
		if !path.IsAbs(component) {
			return fmt.Errorf("environment value for %s requires absolute path components", key)
		}
		if component != path.Clean(component) {
			return fmt.Errorf("environment value for %s requires cleaned path components", key)
		}
		if !slices.Contains(allowedPathComponents, component) {
			return fmt.Errorf("environment value for %s contains a path component outside the sandbox allowlist", key)
		}
	}
	return nil
}

// validateWritableEnvironmentPath restricts path-valued variables to the
// writable scratch tree or the temp filesystem. Read-only source and cache
// paths are rejected explicitly so the rule does not depend on the allowlist
// alone.
func validateWritableEnvironmentPath(key, value string) error {
	if !path.IsAbs(value) {
		return fmt.Errorf("environment value for %s must be an absolute container path", key)
	}
	if value != path.Clean(value) {
		return fmt.Errorf("environment value for %s must be a cleaned container path", key)
	}
	if isUnderContainerPath(value, containerSourcePath) {
		return fmt.Errorf("environment value for %s must not be under the read-only source path", key)
	}
	if isUnderContainerPath(value, containerCachePrefix) {
		return fmt.Errorf("environment value for %s must not be under the read-only cache path", key)
	}
	if !isUnderContainerPath(value, containerScratchPath) && !isUnderContainerPath(value, containerTempPath) {
		return fmt.Errorf(
			"environment value for %s must be under %s or %s",
			key, containerScratchPath, containerTempPath,
		)
	}
	return nil
}

// validateLocaleValue bounds locale values to short printable ASCII strings
// without control characters or whitespace.
func validateLocaleValue(key, value string) error {
	if utf8.RuneCountInString(value) > maxLocaleLength {
		return fmt.Errorf("environment value for %s must not exceed %d characters", key, maxLocaleLength)
	}
	for _, letter := range value {
		if letter < 0x21 || letter > 0x7e {
			return fmt.Errorf("environment value for %s must be printable ASCII without whitespace or control characters", key)
		}
	}
	return nil
}

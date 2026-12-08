// Package sandbox compiles and prepares the trusted execution environment for
// untrusted repository build commands.
//
// The layer sits above internal/oci and imports internal/run for durable
// resource ownership. Docker types never appear here: callers express intent
// through SandboxSpec, and every hardening decision, mount target, host bind
// source, network name, and environment variable is either fixed by this
// package or derived from the spec. A spec that cannot be compiled into a fully
// hardened container is a sandbox policy violation, never a runtime tuning
// knob, so failures are classified oci.FailureSandboxPolicy before the runtime
// is consulted.
package sandbox

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dhjohan/skewsim/internal/oci"
)

// SandboxSpec is the complete request for one untrusted build container.
//
// It deliberately omits privileged mode, capability additions, security
// options, network selection, mount targets, host bind sources, and
// Docker-specific settings. Those are fixed by this package so no caller can
// relax them, and the compiled container inherits only what this spec carries.
type SandboxSpec struct {
	RunID       string
	Component   string
	Image       oci.ImageSpec
	Command     []string
	Entrypoint  []string
	User        string // required numeric uid:gid
	WorkingDir  string
	Source      SourceSpec
	Caches      []CacheSpec
	Environment map[string]string
	Resources   ResourceLimits
}

// SourceSpec is the trusted host source tree. Root is the trusted host root and
// RelativePath is the safe relative path under it that is bound read-only at
// /workspace/source.
type SourceSpec struct {
	Root         string // trusted host root
	RelativePath string // safe relative path under Root
}

// CacheSpec is one read-only content-addressed cache. Root is the trusted host
// root and Name is the safe relative cache component under it that is bound
// read-only at /cache/<Name>.
type CacheSpec struct {
	Root string // trusted host root
	Name string // safe relative cache component under Root
}

// ResourceLimits are the finite execution bounds. TempBytes and ScratchBytes
// bound the two container tmpfs mounts rather than container memory.
type ResourceLimits struct {
	CPUs         float64
	MemoryBytes  int64
	PidsLimit    int64
	TempBytes    int64
	ScratchBytes int64
}

// CompiledSandbox is the trusted result of compiling a spec. The network name
// is fixed policy; the container spec is fully hardened and ready for the
// runtime adapter.
type CompiledSandbox struct {
	NetworkName   string
	ContainerSpec oci.ContainerSpec
}

// Fixed container paths. Mount targets and working directories are restricted
// to these roots so a build can never shadow the runtime namespace.
const (
	containerSourcePath  = "/workspace/source"
	containerScratchPath = "/workspace/scratch"
	containerTempPath    = "/tmp"
	containerCachePrefix = "/cache"
)

// Fixed resource bounds. Values are finite and small enough that a rejected
// spec is a policy decision rather than an operational tuning knob.
const (
	maxCPUs         = 4.0
	maxMemoryBytes  = int64(4 * 1024 * 1024 * 1024)
	maxPidsLimit    = int64(512)
	maxTempBytes    = int64(512 * 1024 * 1024)
	maxScratchBytes = int64(512 * 1024 * 1024)
)

// Fixed identifier and path bounds.
const (
	maxRunIDLength         = 96
	maxComponentLength     = 63
	maxRelativePathLength  = 1024
	maxCacheNameLength     = 128
	maxContainerNameLength = 200
)

// Fixed naming policy. Callers cannot influence resource names.
const (
	runResourcePrefix = "skewsim-"
	networkNameSuffix = "-net"
)

var (
	// runIDPattern accepts DNS-safe characters, so separators, traversal, and
	// control characters are excluded structurally as well as explicitly.
	runIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	// componentPattern is stricter than a Docker name: lowercase only, which
	// keeps ledger keys and resource labels stable across hosts.
	componentPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
)

// Validate reports whether the spec can be compiled into a hardened container.
// Every rejection is classified oci.FailureSandboxPolicy.
func (s SandboxSpec) Validate() error {
	_, err := s.compile()
	return err
}

// Compile validates the spec and returns the fixed network name plus the fully
// hardened container definition. Compilation is deterministic and never mutates
// the receiver or its slices and maps.
func (s SandboxSpec) Compile() (CompiledSandbox, error) {
	compiled, err := s.compile()
	if err != nil {
		return CompiledSandbox{}, err
	}

	spec := oci.ContainerSpec{
		Name:           compiled.containerName,
		Image:          s.Image.Reference,
		Platform:       s.Image.Platform,
		Command:        append([]string(nil), s.Command...),
		Entrypoint:     append([]string(nil), s.Entrypoint...),
		Environment:    append([]string(nil), compiled.environment...),
		WorkingDir:     s.WorkingDir,
		User:           s.User,
		NetworkMode:    compiled.networkName,
		ReadOnlyRootfs: true,
		Privileged:     false,
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges:true"},
		Tmpfs:          sandboxTmpfs(s.Resources),
		Mounts:         compiled.mounts,
		CPUs:           s.Resources.CPUs,
		MemoryBytes:    s.Resources.MemoryBytes,
		PidsLimit:      s.Resources.PidsLimit,
	}
	if err := validateCompiledContainer(spec); err != nil {
		return CompiledSandbox{}, oci.NewError(oci.FailureSandboxPolicy, "validate compiled container", err)
	}
	return CompiledSandbox{NetworkName: compiled.networkName, ContainerSpec: spec}, nil
}

// compiledSandbox carries the derived values shared by validation and
// compilation. Building them once means a spec cannot be valid in one call and
// invalid in the next.
type compiledSandbox struct {
	networkName   string
	containerName string
	sourcePath    string
	caches        []resolvedCache
	mounts        []oci.MountSpec
	environment   []string
}

// resolvedCache is a validated cache with its containment-verified host path.
type resolvedCache struct {
	Name   string
	Source string
}

// compile applies the complete sandbox policy. It is the single source of truth
// for both Validate and Compile.
func (s SandboxSpec) compile() (compiledSandbox, error) {
	if err := validateIdentity(s.RunID, s.Component); err != nil {
		return compiledSandbox{}, oci.NewError(oci.FailureSandboxPolicy, "validate sandbox identity", err)
	}
	if err := validateImage(s.Image); err != nil {
		return compiledSandbox{}, oci.NewError(oci.FailureSandboxPolicy, "validate sandbox image", err)
	}
	if err := validateCommand(s.Command, s.Entrypoint); err != nil {
		return compiledSandbox{}, oci.NewError(oci.FailureSandboxPolicy, "validate sandbox command", err)
	}
	if err := validateSandboxUser(s.User); err != nil {
		return compiledSandbox{}, oci.NewError(oci.FailureSandboxPolicy, "validate sandbox user", err)
	}
	if err := validateResources(s.Resources); err != nil {
		return compiledSandbox{}, oci.NewError(oci.FailureSandboxPolicy, "validate sandbox resources", err)
	}
	if err := validateWorkingDir(s.WorkingDir); err != nil {
		return compiledSandbox{}, oci.NewError(oci.FailureSandboxPolicy, "validate sandbox working directory", err)
	}
	environment, err := compileEnvironment(s.Environment)
	if err != nil {
		return compiledSandbox{}, oci.NewError(oci.FailureSandboxPolicy, "compile sandbox environment", err)
	}
	sourcePath, err := resolveSource(s.Source)
	if err != nil {
		return compiledSandbox{}, oci.NewError(oci.FailureSandboxPolicy, "validate sandbox source", err)
	}
	caches, err := resolveCaches(s.Caches)
	if err != nil {
		return compiledSandbox{}, oci.NewError(oci.FailureSandboxPolicy, "validate sandbox caches", err)
	}

	mounts := make([]oci.MountSpec, 0, len(caches)+1)
	mounts = append(mounts, oci.MountSpec{
		Type:            oci.MountBind,
		Source:          sourcePath,
		Target:          containerSourcePath,
		ReadOnly:        true,
		BindPropagation: "rprivate",
	})
	for _, cache := range caches {
		mounts = append(mounts, oci.MountSpec{
			Type:            oci.MountBind,
			Source:          cache.Source,
			Target:          containerCacheTarget(cache.Name),
			ReadOnly:        true,
			BindPropagation: "rprivate",
		})
	}

	return compiledSandbox{
		networkName:   networkNameFor(s.RunID),
		containerName: containerNameFor(s.RunID, s.Component),
		sourcePath:    sourcePath,
		caches:        caches,
		mounts:        mounts,
		environment:   environment,
	}, nil
}

// networkNameFor is fixed policy: the run-scoped internal network name.
func networkNameFor(runID string) string {
	return runResourcePrefix + runID + networkNameSuffix
}

// containerNameFor is fixed policy: the run-scoped container name.
func containerNameFor(runID, component string) string {
	return runResourcePrefix + runID + "-" + component
}

// containerCacheTarget maps a cache name to its fixed read-only target.
func containerCacheTarget(name string) string {
	return path.Join(containerCachePrefix, name)
}

// sandboxTmpfs builds the only two writable container filesystems, each with
// bounded size and hardening options.
func sandboxTmpfs(limits ResourceLimits) map[string]string {
	return map[string]string{
		containerTempPath:    fmt.Sprintf("size=%d,noexec,nosuid,nodev,mode=1777", limits.TempBytes),
		containerScratchPath: fmt.Sprintf("size=%d,noexec,nosuid,nodev,mode=1777", limits.ScratchBytes),
	}
}

func validateIdentity(runID, component string) error {
	if err := validateRunID(runID); err != nil {
		return fmt.Errorf("run ID: %w", err)
	}
	if err := validateComponent(component); err != nil {
		return fmt.Errorf("component: %w", err)
	}
	return nil
}

// validateRunID enforces safe DNS/Docker label syntax with a length bound.
func validateRunID(value string) error {
	if value == "" {
		return errors.New("must not be empty")
	}
	if utf8.RuneCountInString(value) > maxRunIDLength {
		return fmt.Errorf("must not exceed %d characters", maxRunIDLength)
	}
	if strings.ContainsAny(value, `/\`) {
		return errors.New("must not contain path separators")
	}
	if value == "." || value == ".." || strings.Contains(value, "..") {
		return errors.New("must not contain traversal")
	}
	if err := requireNoControlCharacters("run ID", value); err != nil {
		return err
	}
	if !runIDPattern.MatchString(value) {
		return errors.New("must use DNS-safe characters and start with a letter or digit")
	}
	return nil
}

// validateComponent enforces the stricter lowercase component syntax.
func validateComponent(value string) error {
	if value == "" {
		return errors.New("must not be empty")
	}
	if utf8.RuneCountInString(value) > maxComponentLength {
		return fmt.Errorf("must not exceed %d characters", maxComponentLength)
	}
	if strings.ContainsAny(value, `/\`) {
		return errors.New("must not contain path separators")
	}
	if value == "." || value == ".." || strings.Contains(value, "..") {
		return errors.New("must not contain traversal")
	}
	if err := requireNoControlCharacters("component", value); err != nil {
		return err
	}
	if !componentPattern.MatchString(value) {
		return fmt.Errorf("must be lowercase and match [a-z0-9][a-z0-9._-] within %d characters", maxComponentLength)
	}
	return nil
}

func validateImage(spec oci.ImageSpec) error {
	if strings.TrimSpace(spec.Reference) == "" {
		return errors.New("image reference is required")
	}
	if strings.TrimSpace(spec.Reference) != spec.Reference {
		return errors.New("image reference must not have leading or trailing whitespace")
	}
	if err := requireNoControlCharacters("image reference", spec.Reference); err != nil {
		return err
	}
	if spec.Platform != "" {
		if _, _, _, err := oci.ParsePlatform(spec.Platform); err != nil {
			return fmt.Errorf("image platform: %w", err)
		}
	}
	if spec.ExpectedDigest != "" {
		if strings.TrimSpace(spec.ExpectedDigest) != spec.ExpectedDigest {
			return errors.New("image expected digest must not have leading or trailing whitespace")
		}
		if err := requireNoControlCharacters("image expected digest", spec.ExpectedDigest); err != nil {
			return err
		}
	}
	return nil
}

func validateCommand(command, entrypoint []string) error {
	if len(command) == 0 && len(entrypoint) == 0 {
		return errors.New("command or entrypoint is required")
	}
	for i, argument := range command {
		if err := requireNoShellControlCharacters(fmt.Sprintf("command argument %d", i), argument); err != nil {
			return err
		}
	}
	for i, argument := range entrypoint {
		if err := requireNoShellControlCharacters(fmt.Sprintf("entrypoint argument %d", i), argument); err != nil {
			return err
		}
	}
	return nil
}

// requireNoShellControlCharacters allows only newlines and tabs inside shell
// payloads. A multi-line shell script is a valid command, while every other
// control character remains a sandbox policy violation.
func requireNoShellControlCharacters(label, value string) error {
	for _, letter := range value {
		if letter == '\n' || letter == '\t' {
			continue
		}
		if letter < 0x20 || letter == 0x7f {
			return fmt.Errorf("%s must not contain control characters other than newline and tab", label)
		}
	}
	return nil
}

// validateSandboxUser requires an explicit numeric uid:gid. Names resolve
// differently per image, so the sandbox refuses to guess an identity.
func validateSandboxUser(user string) error {
	if strings.TrimSpace(user) == "" {
		return errors.New("user must be numeric uid:gid")
	}
	parts := strings.Split(user, ":")
	if len(parts) != 2 {
		return fmt.Errorf("user %q must be exactly uid:gid", user)
	}
	uid, err := parsePositiveID(parts[0])
	if err != nil {
		return fmt.Errorf("user %q: uid %w", user, err)
	}
	gid, err := parsePositiveID(parts[1])
	if err != nil {
		return fmt.Errorf("user %q: gid %w", user, err)
	}
	if uid == 0 || gid == 0 {
		return fmt.Errorf("user %q must not run as root", user)
	}
	return nil
}

func validateResources(limits ResourceLimits) error {
	if math.IsNaN(limits.CPUs) || math.IsInf(limits.CPUs, 0) {
		return fmt.Errorf("CPU limit must be a finite number, got %v", limits.CPUs)
	}
	if limits.CPUs <= 0 || limits.CPUs > maxCPUs {
		return fmt.Errorf("CPU limit must be greater than zero and at most %g", maxCPUs)
	}
	if limits.MemoryBytes <= 0 {
		return errors.New("memory limit must be greater than zero")
	}
	if limits.MemoryBytes > maxMemoryBytes {
		return fmt.Errorf("memory limit %d exceeds the maximum of %d bytes", limits.MemoryBytes, maxMemoryBytes)
	}
	if limits.PidsLimit <= 0 {
		return errors.New("PID limit must be greater than zero")
	}
	if limits.PidsLimit > maxPidsLimit {
		return fmt.Errorf("PID limit %d exceeds the maximum of %d", limits.PidsLimit, maxPidsLimit)
	}
	if limits.TempBytes <= 0 {
		return errors.New("temp filesystem limit must be greater than zero")
	}
	if limits.TempBytes > maxTempBytes {
		return fmt.Errorf("temp filesystem limit %d exceeds the maximum of %d bytes", limits.TempBytes, maxTempBytes)
	}
	if limits.ScratchBytes <= 0 {
		return errors.New("scratch filesystem limit must be greater than zero")
	}
	if limits.ScratchBytes > maxScratchBytes {
		return fmt.Errorf("scratch filesystem limit %d exceeds the maximum of %d bytes", limits.ScratchBytes, maxScratchBytes)
	}
	return nil
}

// validateWorkingDir restricts the container working directory to the writable
// scratch tree or the read-only source tree. Root, parent, cache, and other
// protected paths are rejected.
func validateWorkingDir(workingDir string) error {
	if strings.TrimSpace(workingDir) == "" {
		return errors.New("working directory is required")
	}
	if err := requireNoControlCharacters("working directory", workingDir); err != nil {
		return err
	}
	if !path.IsAbs(workingDir) {
		return errors.New("working directory must be an absolute container path")
	}
	if workingDir != path.Clean(workingDir) {
		return errors.New("working directory must be a cleaned container path")
	}
	if !isUnderContainerPath(workingDir, containerSourcePath) && !isUnderContainerPath(workingDir, containerScratchPath) {
		return fmt.Errorf(
			"working directory must be %s, %s, or nested under either",
			containerSourcePath, containerScratchPath,
		)
	}
	return nil
}

// isUnderContainerPath reports whether candidate is root exactly or nested
// beneath it. Sibling paths with a shared prefix are not nested.
func isUnderContainerPath(candidate, root string) bool {
	return candidate == root || strings.HasPrefix(candidate, root+"/")
}

// resolveSource validates the trusted source root and resolves the real path
// under it, rejecting symlink escapes.
func resolveSource(spec SourceSpec) (string, error) {
	root, err := resolveTrustedRoot("source root", spec.Root)
	if err != nil {
		return "", err
	}
	if err := validateRelativeComponent("source relative path", spec.RelativePath, maxRelativePathLength); err != nil {
		return "", err
	}
	resolved, err := resolveUnderRoot(root, spec.RelativePath)
	if err != nil {
		return "", fmt.Errorf("source path: %w", err)
	}
	if err := requireDirectory("source path", resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

// resolveCaches validates every cache root and name, rejects duplicate or
// conflicting targets, and resolves each containment-verified host path.
func resolveCaches(specs []CacheSpec) ([]resolvedCache, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	resolved := make([]resolvedCache, 0, len(specs))
	names := make(map[string]struct{}, len(specs))
	targets := make(map[string]string, len(specs))
	for i, spec := range specs {
		root, err := resolveTrustedRoot(fmt.Sprintf("cache %d root", i), spec.Root)
		if err != nil {
			return nil, err
		}
		if err := validateRelativeComponent(fmt.Sprintf("cache %d name", i), spec.Name, maxCacheNameLength); err != nil {
			return nil, err
		}
		if _, duplicate := names[spec.Name]; duplicate {
			return nil, fmt.Errorf("duplicate cache name %q", spec.Name)
		}
		target := containerCacheTarget(spec.Name)
		for existing, existingName := range targets {
			if containerTargetsConflict(existing, target) {
				return nil, fmt.Errorf(
					"cache %q target %s conflicts with cache %q target %s",
					spec.Name, target, existingName, existing,
				)
			}
		}
		source, err := resolveUnderRoot(root, spec.Name)
		if err != nil {
			return nil, fmt.Errorf("cache %d path: %w", i, err)
		}
		if err := requireDirectory(fmt.Sprintf("cache %d path", i), source); err != nil {
			return nil, err
		}
		names[spec.Name] = struct{}{}
		targets[target] = spec.Name
		resolved = append(resolved, resolvedCache{Name: spec.Name, Source: source})
	}
	return resolved, nil
}

// resolveTrustedRoot validates an absolute trusted host root and resolves it so
// containment comparisons use real paths.
func resolveTrustedRoot(label, root string) (string, error) {
	if err := requireNoControlCharacters(label, root); err != nil {
		return "", err
	}
	if strings.TrimSpace(root) == "" {
		return "", fmt.Errorf("%s is required", label)
	}
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("%s %q must be an absolute host path", label, root)
	}
	if root != filepath.Clean(root) {
		return "", fmt.Errorf("%s %q must be a cleaned host path", label, root)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("%s %q is not resolvable: %w", label, root, err)
	}
	return resolved, nil
}

// validateRelativeComponent applies the safe relative-path rules shared by
// source paths and cache names: relative, cleaned, no traversal, no
// backslashes.
func validateRelativeComponent(label, value string, limit int) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s is required", label)
	}
	if utf8.RuneCountInString(value) > limit {
		return fmt.Errorf("%s must not exceed %d characters", label, limit)
	}
	if strings.ContainsRune(value, '\\') {
		return fmt.Errorf("%s must not contain backslashes", label)
	}
	if path.IsAbs(value) {
		return fmt.Errorf("%s must be relative", label)
	}
	if err := requireNoControlCharacters(label, value); err != nil {
		return err
	}
	if value != path.Clean(value) {
		return fmt.Errorf("%s must be a cleaned relative path", label)
	}
	for _, element := range strings.Split(value, "/") {
		if element == "" || element == "." || element == ".." {
			return fmt.Errorf("%s must not contain empty, current, or parent elements", label)
		}
	}
	return nil
}

// resolveUnderRoot joins a validated relative component onto a resolved root
// and verifies the result stays inside that root after symlink resolution.
func resolveUnderRoot(root, relative string) (string, error) {
	candidate := filepath.Join(root, filepath.FromSlash(relative))
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", fmt.Errorf("%s is not resolvable: %w", candidate, err)
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil {
		return "", fmt.Errorf("compare %s with trusted root: %w", resolved, err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s escapes the trusted root", resolved)
	}
	return resolved, nil
}

// requireDirectory reports whether a resolved path is an existing directory.
func requireDirectory(label, resolved string) error {
	info, err := os.Stat(resolved)
	if err != nil {
		return fmt.Errorf("%s %s is not accessible: %w", label, resolved, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s %s is not a directory", label, resolved)
	}
	return nil
}

// containerTargetsConflict reports whether two container mount targets are
// identical or nested, so one mount cannot shadow another.
func containerTargetsConflict(existing, candidate string) bool {
	if existing == candidate {
		return true
	}
	return strings.HasPrefix(candidate, existing+"/") || strings.HasPrefix(existing, candidate+"/")
}

// validateCompiledContainer re-checks the generated definition. Compilation is
// deterministic, so this guard only fails if a policy decision here and in the
// oci adapter ever disagree.
func validateCompiledContainer(spec oci.ContainerSpec) error {
	if strings.TrimSpace(spec.Name) == "" {
		return errors.New("compiled container name is required")
	}
	if utf8.RuneCountInString(spec.Name) > maxContainerNameLength {
		return fmt.Errorf("compiled container name must not exceed %d characters", maxContainerNameLength)
	}
	if strings.TrimSpace(spec.Image) == "" {
		return errors.New("compiled container image is required")
	}
	switch {
	case spec.NetworkMode == "" || spec.NetworkMode == "none":
		return errors.New("compiled network mode must name the run-scoped network")
	case strings.EqualFold(spec.NetworkMode, "default"),
		strings.HasPrefix(strings.ToLower(spec.NetworkMode), "host"),
		strings.HasPrefix(strings.ToLower(spec.NetworkMode), "container:"):
		return fmt.Errorf("compiled network mode %q is not a run-scoped network", spec.NetworkMode)
	}
	if spec.Privileged {
		return errors.New("compiled container must not be privileged")
	}
	if !spec.ReadOnlyRootfs {
		return errors.New("compiled container must use a read-only root filesystem")
	}
	if !containsFold(spec.CapDrop, "ALL") {
		return errors.New(`compiled container must drop "ALL" capabilities`)
	}
	if !containsFold(spec.SecurityOpt, "no-new-privileges:true") {
		return errors.New("compiled container must set no-new-privileges:true")
	}
	if spec.PidsLimit <= 0 || spec.MemoryBytes <= 0 || spec.CPUs <= 0 {
		return errors.New("compiled container must carry finite resource limits")
	}
	if err := validateCompiledTmpfs(spec.Tmpfs); err != nil {
		return err
	}
	targets := make(map[string]struct{}, len(spec.Mounts)+len(spec.Tmpfs))
	for tmpfsTarget := range spec.Tmpfs {
		targets[tmpfsTarget] = struct{}{}
	}
	for i, mount := range spec.Mounts {
		if mount.Type != oci.MountBind {
			return fmt.Errorf("compiled mount %d must be a bind mount", i)
		}
		if !mount.ReadOnly {
			return fmt.Errorf("compiled mount %d must be read-only", i)
		}
		if mount.BindPropagation != "rprivate" {
			return fmt.Errorf("compiled mount %d must use rprivate bind propagation", i)
		}
		if !filepath.IsAbs(mount.Source) {
			return fmt.Errorf("compiled mount %d must bind an absolute host path", i)
		}
		if !path.IsAbs(mount.Target) || mount.Target != path.Clean(mount.Target) {
			return fmt.Errorf("compiled mount %d target %q must be an absolute cleaned container path", i, mount.Target)
		}
		if mount.Target == "/" || mount.Target == "/proc" || mount.Target == "/sys" || mount.Target == "/dev" {
			return fmt.Errorf("compiled mount %d target %q is a protected path", i, mount.Target)
		}
		if !isUnderContainerPath(mount.Target, containerSourcePath) && !isUnderContainerPath(mount.Target, containerCachePrefix) {
			return fmt.Errorf("compiled mount %d target %q is outside the fixed sandbox paths", i, mount.Target)
		}
		for existing := range targets {
			if containerTargetsConflict(existing, mount.Target) {
				return fmt.Errorf("compiled mount %d target %q conflicts with target %q", i, mount.Target, existing)
			}
		}
		targets[mount.Target] = struct{}{}
	}
	return nil
}

// validateCompiledTmpfs requires exactly the two fixed writable targets with
// hardening options.
func validateCompiledTmpfs(entries map[string]string) error {
	if len(entries) != 2 {
		return fmt.Errorf("compiled container must declare exactly 2 tmpfs targets, found %d", len(entries))
	}
	for _, target := range []string{containerTempPath, containerScratchPath} {
		options, ok := entries[target]
		if !ok {
			return fmt.Errorf("compiled container is missing the required tmpfs target %s", target)
		}
		for _, required := range []string{"size=", "noexec", "nosuid", "nodev", "mode=1777"} {
			if !strings.Contains(options, required) {
				return fmt.Errorf("compiled tmpfs %s is missing required option %q", target, required)
			}
		}
	}
	return nil
}

// parsePositiveID accepts only decimal digits, so signs, whitespace, NUL bytes,
// and name components are rejected before they reach the runtime.
func parsePositiveID(value string) (int64, error) {
	if value == "" {
		return 0, errors.New("must be a positive decimal number")
	}
	for _, digit := range value {
		if digit < '0' || digit > '9' {
			return 0, fmt.Errorf("must be a positive decimal number, got %q", value)
		}
	}
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("must be a positive decimal number, got %q", value)
	}
	if id <= 0 {
		return 0, errors.New("must be greater than zero")
	}
	return id, nil
}

// requireNoControlCharacters rejects control characters in values the runtime
// interprets, so a spec cannot smuggle a control sequence to the daemon.
func requireNoControlCharacters(label, value string) error {
	for _, letter := range value {
		if letter < 0x20 || letter == 0x7f {
			return fmt.Errorf("%s must not contain control characters", label)
		}
	}
	return nil
}

func containsFold(values []string, want string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), want) {
			return true
		}
	}
	return false
}

package oci

import (
	"context"
	"fmt"
	"runtime"
	"strconv"
	"strings"
)

// MinimumAPIVersion is the oldest Docker Engine API accepted by Phase 2.
// Docker 20.10 introduced API 1.41, which is the baseline for the hardened
// host configuration used by later phases.
const MinimumAPIVersion = "1.41"

// CheckStatus is a readiness result.
type CheckStatus string

const (
	CheckPass    CheckStatus = "pass"
	CheckWarning CheckStatus = "warning"
	CheckFail    CheckStatus = "fail"
)

// Check is one auditable readiness decision.
type Check struct {
	Name   string
	Status CheckStatus
	Detail string
}

// ReadinessPolicy defines required versus advisory runtime capabilities.
type ReadinessPolicy struct {
	RequireLinux       bool
	RequireHostLinux   bool
	RequireRootless    bool
	RequireSeccomp     bool
	RequirePidsLimit   bool
	RequireMemoryLimit bool
	MinAPIVersion      string
}

// StrictReadinessPolicy is the product default for untrusted-code execution.
func StrictReadinessPolicy() ReadinessPolicy {
	return ReadinessPolicy{
		RequireLinux:       true,
		RequireHostLinux:   true,
		RequireRootless:    true,
		RequireSeccomp:     true,
		RequirePidsLimit:   true,
		RequireMemoryLimit: true,
		MinAPIVersion:      MinimumAPIVersion,
	}
}

// Readiness is the complete runtime capability assessment.
type Readiness struct {
	Info   RuntimeInfo
	Checks []Check
	Ready  bool
}

// CheckReadiness probes the runtime and evaluates required capabilities.
// A failed check returns a classified error together with the full readiness
// result so callers can report exact reasons rather than only a boolean.
func CheckReadiness(ctx context.Context, prober Prober, policy ReadinessPolicy) (Readiness, error) {
	if prober == nil {
		return Readiness{}, NewError(FailureRuntimeUnavailable, "readiness", fmt.Errorf("runtime prober is nil"))
	}
	if policy.MinAPIVersion == "" {
		policy.MinAPIVersion = MinimumAPIVersion
	}

	info, err := prober.Probe(ctx)
	if err != nil {
		if _, classified := KindOf(err); !classified {
			err = NewError(FailureRuntimeUnavailable, "probe runtime", err)
		}
		return Readiness{}, err
	}

	readiness := Readiness{
		Info:   info,
		Checks: make([]Check, 0, 8),
	}
	readiness.add(Check{
		Name:   "runtime",
		Status: CheckPass,
		Detail: fmt.Sprintf("runtime %s, server %s, API %s", info.Name, info.ServerVersion, info.APIVersion),
	})

	isLinux := strings.EqualFold(info.OSType, "linux")
	switch {
	case isLinux:
		readiness.add(Check{Name: "linux", Status: CheckPass, Detail: "Linux container platform detected"})
	case policy.RequireLinux:
		readiness.add(Check{Name: "linux", Status: CheckFail, Detail: "Linux container platform is required"})
	default:
		readiness.add(Check{Name: "linux", Status: CheckWarning, Detail: fmt.Sprintf("non-Linux container platform %q detected", info.OSType)})
	}

	switch {
	case !policy.RequireHostLinux:
	case runtime.GOOS == "linux":
		readiness.add(Check{Name: "host_linux", Status: CheckPass, Detail: "Linux host detected"})
	default:
		readiness.add(Check{Name: "host_linux", Status: CheckFail, Detail: fmt.Sprintf("Linux host is required; detected %s", runtime.GOOS)})
	}

	if atLeast, versionErr := apiVersionAtLeast(info.APIVersion, policy.MinAPIVersion); versionErr != nil {
		status := CheckWarning
		if policy.MinAPIVersion != "" {
			status = CheckFail
		}
		readiness.add(Check{Name: "api_version", Status: status, Detail: versionErr.Error()})
	} else if !atLeast {
		readiness.add(Check{
			Name:   "api_version",
			Status: CheckFail,
			Detail: fmt.Sprintf("API %s is older than required %s", info.APIVersion, policy.MinAPIVersion),
		})
	} else {
		readiness.add(Check{Name: "api_version", Status: CheckPass, Detail: "API version is supported"})
	}

	if info.Rootless {
		readiness.add(Check{Name: "rootless", Status: CheckPass, Detail: "rootless daemon detected"})
	} else if policy.RequireRootless {
		readiness.add(Check{Name: "rootless", Status: CheckFail, Detail: "rootless daemon is required"})
	} else {
		readiness.add(Check{Name: "rootless", Status: CheckWarning, Detail: "rootful daemon selected by policy"})
	}

	if info.Seccomp {
		readiness.add(Check{Name: "seccomp", Status: CheckPass, Detail: "seccomp is available"})
	} else if policy.RequireSeccomp {
		readiness.add(Check{Name: "seccomp", Status: CheckFail, Detail: "seccomp is required but not reported"})
	} else {
		readiness.add(Check{Name: "seccomp", Status: CheckWarning, Detail: "seccomp was not reported by the runtime"})
	}

	if info.PidsLimit {
		readiness.add(Check{Name: "pids_limit", Status: CheckPass, Detail: "PID limits are supported"})
	} else if policy.RequirePidsLimit {
		readiness.add(Check{Name: "pids_limit", Status: CheckFail, Detail: "PID limits are required but unsupported"})
	} else {
		readiness.add(Check{Name: "pids_limit", Status: CheckWarning, Detail: "PID limits are not supported"})
	}

	if info.MemoryLimit {
		readiness.add(Check{Name: "memory_limit", Status: CheckPass, Detail: "memory limits are supported"})
	} else if policy.RequireMemoryLimit {
		readiness.add(Check{Name: "memory_limit", Status: CheckFail, Detail: "memory limits are required but unsupported"})
	} else {
		readiness.add(Check{Name: "memory_limit", Status: CheckWarning, Detail: "memory limits are not supported"})
	}

	if info.CgroupVersion == "2" {
		readiness.add(Check{Name: "cgroup", Status: CheckPass, Detail: "cgroup v2 detected"})
	} else {
		readiness.add(Check{Name: "cgroup", Status: CheckWarning, Detail: fmt.Sprintf("cgroup version %q detected; cgroup v2 is preferred", info.CgroupVersion)})
	}

	var failed []string
	for _, check := range readiness.Checks {
		if check.Status == CheckFail {
			failed = append(failed, check.Name+": "+check.Detail)
		}
	}
	readiness.Ready = len(failed) == 0
	if !readiness.Ready {
		return readiness, NewError(
			FailureRuntimeUnsupported,
			"runtime readiness",
			fmt.Errorf("failed checks: %s", strings.Join(failed, "; ")),
		)
	}
	return readiness, nil
}

func (r *Readiness) add(check Check) {
	r.Checks = append(r.Checks, check)
}

func apiVersionAtLeast(current, minimum string) (bool, error) {
	currentMajor, currentMinor, err := parseAPIVersion(current)
	if err != nil {
		return false, fmt.Errorf("invalid runtime API version %q: %w", current, err)
	}
	minMajor, minMinor, err := parseAPIVersion(minimum)
	if err != nil {
		return false, fmt.Errorf("invalid minimum API version %q: %w", minimum, err)
	}
	if currentMajor != minMajor {
		return currentMajor > minMajor, nil
	}
	return currentMinor >= minMinor, nil
}

func parseAPIVersion(value string) (int, int, error) {
	parts := strings.Split(strings.TrimSpace(value), ".")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("expected exactly major.minor")
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil || major < 0 {
		return 0, 0, fmt.Errorf("invalid major component")
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil || minor < 0 {
		return 0, 0, fmt.Errorf("invalid minor component")
	}
	return major, minor, nil
}

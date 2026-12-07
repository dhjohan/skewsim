package oci_test

import (
	"context"
	"errors"
	"runtime"
	"testing"

	"github.com/dhjohan/skewsim/internal/oci"
)

func strictPolicy(t *testing.T) oci.ReadinessPolicy {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("strict readiness policy targets Linux hosts")
	}
	return oci.StrictReadinessPolicy()
}

type fakeProber struct {
	info oci.RuntimeInfo
	err  error
}

func (f fakeProber) Probe(context.Context) (oci.RuntimeInfo, error) {
	return f.info, f.err
}

func healthyInfo() oci.RuntimeInfo {
	return oci.RuntimeInfo{
		Name:            "docker",
		ServerVersion:   "28.5.2",
		APIVersion:      "1.51",
		OSType:          "linux",
		Architecture:    "amd64",
		CgroupVersion:   "2",
		Rootless:        true,
		Seccomp:         true,
		SecurityOptions: []string{"name=seccomp,profile=builtin", "name=rootless"},
		MemoryLimit:     true,
		PidsLimit:       true,
	}
}

func findCheck(t *testing.T, readiness oci.Readiness, name string) oci.Check {
	t.Helper()
	for _, check := range readiness.Checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("readiness check %q not found: %+v", name, readiness.Checks)
	return oci.Check{}
}

func TestStrictReadinessPassesHealthyRuntime(t *testing.T) {
	readiness, err := oci.CheckReadiness(t.Context(), fakeProber{info: healthyInfo()}, strictPolicy(t))
	if err != nil {
		t.Fatalf("CheckReadiness: %v", err)
	}
	if !readiness.Ready {
		t.Fatal("readiness.Ready = false")
	}
	for _, name := range []string{"runtime", "linux", "api_version", "rootless", "seccomp", "pids_limit", "memory_limit", "cgroup"} {
		if check := findCheck(t, readiness, name); check.Status == oci.CheckFail {
			t.Errorf("check %s failed: %+v", name, check)
		}
	}
}

func TestStrictReadinessRejectsRootfulRuntime(t *testing.T) {
	info := healthyInfo()
	info.Rootless = false

	readiness, err := oci.CheckReadiness(t.Context(), fakeProber{info: info}, strictPolicy(t))
	if !oci.IsKind(err, oci.FailureRuntimeUnsupported) {
		t.Fatalf("error = %v, want FailureRuntimeUnsupported", err)
	}
	if readiness.Ready {
		t.Fatal("rootful runtime marked ready under strict policy")
	}
	if check := findCheck(t, readiness, "rootless"); check.Status != oci.CheckFail {
		t.Errorf("rootless check = %+v, want fail", check)
	}
}

func TestReadinessWarnsAboutRootfulRuntimeWhenAllowed(t *testing.T) {
	info := healthyInfo()
	info.Rootless = false
	policy := oci.ReadinessPolicy{
		RequireLinux:       true,
		MinAPIVersion:      oci.MinimumAPIVersion,
		RequirePidsLimit:   true,
		RequireMemoryLimit: true,
	}

	readiness, err := oci.CheckReadiness(t.Context(), fakeProber{info: info}, policy)
	if err != nil {
		t.Fatalf("CheckReadiness: %v", err)
	}
	if !readiness.Ready {
		t.Fatal("readiness.Ready = false")
	}
	if check := findCheck(t, readiness, "rootless"); check.Status != oci.CheckWarning {
		t.Errorf("rootless check = %+v, want warning", check)
	}
}

func TestStrictReadinessRejectsMissingSecurityFeatures(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*oci.RuntimeInfo)
		check  string
	}{
		{
			name:   "non-linux",
			mutate: func(info *oci.RuntimeInfo) { info.OSType = "windows" },
			check:  "linux",
		},
		{
			name:   "old-api",
			mutate: func(info *oci.RuntimeInfo) { info.APIVersion = "1.30" },
			check:  "api_version",
		},
		{
			name:   "no-seccomp",
			mutate: func(info *oci.RuntimeInfo) { info.Seccomp = false },
			check:  "seccomp",
		},
		{
			name:   "no-pid-limit",
			mutate: func(info *oci.RuntimeInfo) { info.PidsLimit = false },
			check:  "pids_limit",
		},
		{
			name:   "no-memory-limit",
			mutate: func(info *oci.RuntimeInfo) { info.MemoryLimit = false },
			check:  "memory_limit",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			info := healthyInfo()
			test.mutate(&info)
			readiness, err := oci.CheckReadiness(t.Context(), fakeProber{info: info}, strictPolicy(t))
			if !oci.IsKind(err, oci.FailureRuntimeUnsupported) {
				t.Fatalf("error = %v, want FailureRuntimeUnsupported", err)
			}
			if check := findCheck(t, readiness, test.check); check.Status != oci.CheckFail {
				t.Errorf("check %s = %+v, want fail", test.check, check)
			}
		})
	}
}

func TestReadinessRejectsNilProber(t *testing.T) {
	_, err := oci.CheckReadiness(t.Context(), nil, strictPolicy(t))
	if !oci.IsKind(err, oci.FailureRuntimeUnavailable) {
		t.Fatalf("error = %v, want FailureRuntimeUnavailable", err)
	}
}

func TestReadinessClassifiesProbeFailure(t *testing.T) {
	_, err := oci.CheckReadiness(t.Context(), fakeProber{
		err: errors.New("cannot connect"),
	}, strictPolicy(t))
	if !oci.IsKind(err, oci.FailureRuntimeUnavailable) {
		t.Fatalf("error = %v, want FailureRuntimeUnavailable", err)
	}
}

func TestReadinessPreservesClassifiedProbeFailure(t *testing.T) {
	classified := oci.NewError(oci.FailureRuntimeUnavailable, "ping", errors.New("daemon down"))
	_, err := oci.CheckReadiness(t.Context(), fakeProber{err: classified}, strictPolicy(t))
	if !oci.IsKind(err, oci.FailureRuntimeUnavailable) {
		t.Fatalf("error = %v, want classified failure", err)
	}
}

func TestAPIVersionComparison(t *testing.T) {
	// Exercise through the public readiness path because the comparison helper
	// is intentionally unexported.
	tests := []struct {
		current  string
		minimum  string
		wantFail bool
	}{
		{"1.41", "1.41", false},
		{"1.42", "1.41", false},
		{"2.0", "1.99", false},
		{"1.40", "1.41", true},
		{"1.9", "1.10", true},
		{"1.41.0", "1.41", true},
		{"1.41.x", "1.41", true},
		{"", "1.41", true},
		{"broken", "1.41", true},
	}
	for _, test := range tests {
		info := healthyInfo()
		info.APIVersion = test.current
		readiness, _ := oci.CheckReadiness(t.Context(), fakeProber{info: info}, oci.ReadinessPolicy{
			RequireLinux:  true,
			MinAPIVersion: test.minimum,
		})
		check := findCheck(t, readiness, "api_version")
		if test.wantFail && check.Status != oci.CheckFail {
			t.Errorf("API %q vs %q: check = %+v, want fail", test.current, test.minimum, check)
		}
		if !test.wantFail && check.Status == oci.CheckFail {
			t.Errorf("API %q vs %q: check = %+v, want pass", test.current, test.minimum, check)
		}
	}
}

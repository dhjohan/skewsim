package database

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/dhjohan/skewsim/internal/oci"
)

// TestSpecValidationRejectsUntenableRequests checks that an invalid spec is a
// policy decision made before any runtime call, ledger write, or side effect.
func TestSpecValidationRejectsUntenableRequests(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Spec)
	}{
		{"nil run", func(s *Spec) { s.Run = nil }},
		{"nil runtime", func(s *Spec) { s.Runtime = nil }},
		{"empty run id", func(s *Spec) { s.RunID = "" }},
		{"run id with path separator", func(s *Spec) { s.RunID = "run/../escape" }},
		{"run id with backslash", func(s *Spec) { s.RunID = `run\x` }},
		{"run id with traversal", func(s *Spec) { s.RunID = "run_.." }},
		{"run id with control character", func(s *Spec) { s.RunID = "run_abc\x00" }},
		{"run id with space", func(s *Spec) { s.RunID = "run abc" }},
		{"run id mismatch with run record", func(s *Spec) { s.RunID = "run_ffffffffffffffff" }},
		{"empty component", func(s *Spec) { s.Component = "" }},
		{"uppercase component", func(s *Spec) { s.Component = "Postgres" }},
		{"component with separator", func(s *Spec) { s.Component = "postgres/service" }},
		{"empty tool version", func(s *Spec) { s.ToolVersion = "  " }},
		{"tool version with control character", func(s *Spec) { s.ToolVersion = "v\x01" }},
		{"empty image reference", func(s *Spec) { s.Image.Reference = "" }},
		{"image reference with control character", func(s *Spec) { s.Image.Reference = "postgres:17\x01" }},
		{"missing image digest", func(s *Spec) { s.Image.ExpectedDigest = "" }},
		{"whitespace image digest", func(s *Spec) { s.Image.ExpectedDigest = " " + serviceImageDigest }},
		{"short image digest", func(s *Spec) { s.Image.ExpectedDigest = "sha256:abc" }},
		{"non-sha256 image digest", func(s *Spec) { s.Image.ExpectedDigest = "md5:" + strings.Repeat("a", 32) }},
		{"uppercase image digest", func(s *Spec) { s.Image.ExpectedDigest = strings.ToUpper(serviceImageDigest) }},
		{"wrong image platform", func(s *Spec) { s.Image.Platform = "linux/arm64" }},
		{"empty image platform", func(s *Spec) { s.Image.Platform = "" }},
		{"zero cpus", func(s *Spec) { s.CPUs = 0 }},
		{"negative cpus", func(s *Spec) { s.CPUs = -1 }},
		{"NaN cpus", func(s *Spec) { s.CPUs = math.NaN() }},
		{"infinite cpus", func(s *Spec) { s.CPUs = math.Inf(1) }},
		{"cpus above maximum", func(s *Spec) { s.CPUs = 4.1 }},
		{"zero memory", func(s *Spec) { s.MemoryBytes = 0 }},
		{"negative memory", func(s *Spec) { s.MemoryBytes = -1 }},
		{"memory above maximum", func(s *Spec) { s.MemoryBytes = 5 * 1024 * 1024 * 1024 }},
		{"zero pids", func(s *Spec) { s.PidsLimit = 0 }},
		{"negative pids", func(s *Spec) { s.PidsLimit = -1 }},
		{"pids above maximum", func(s *Spec) { s.PidsLimit = 513 }},
		{"negative ready timeout", func(s *Spec) { s.ReadyTimeout = -1 }},
		{"ready timeout above maximum", func(s *Spec) { s.ReadyTimeout = 31 * time.Minute }},
		{"network name with space", func(s *Spec) { s.NetworkName = "bad name" }},
		{"network name with separator", func(s *Spec) { s.NetworkName = "bad/name" }},
		{"network name too long", func(s *Spec) { s.NetworkName = strings.Repeat("n", maxResourceNameLen+1) }},
		{"network name with colon", func(s *Spec) { s.NetworkName = "network:name" }},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			spec, fake := validSpec(t)
			testCase.mutate(&spec)

			_, err := Start(t.Context(), spec)
			if err == nil {
				t.Fatalf("Start succeeded for %s", testCase.name)
			}
			if !IsKind(err, DatabaseSpecInvalid) {
				t.Fatalf("Start error = %v, want %s", err, DatabaseSpecInvalid)
			}

			// No runtime call, no ledger entry, no removal. A nil run leaves
			// nothing to reconcile either.
			if order := fake.snapshotOrder(); len(order) != 0 {
				t.Errorf("runtime calls = %v, want none", order)
			}
			if spec.Run != nil {
				if resources := ledgerResources(t, spec.Run); len(resources) != 0 {
					t.Errorf("ledger resources = %+v, want none", resources)
				}
			}
		})
	}
}

// TestSpecValidationAcceptsDefaults checks that an omitted ready timeout and
// omitted resource names are accepted and defaulted deterministically.
func TestSpecValidationAcceptsDefaults(t *testing.T) {
	spec, fake := validSpec(t)
	spec.ReadyTimeout = 0

	withFakeReadyDriver(t)
	service, err := Start(t.Context(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		if err := service.Close(t.Context()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	compiled, err := spec.compile()
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if compiled.ReadyTimeout != DefaultReadyTimeout {
		t.Errorf("ready timeout = %s, want %s", compiled.ReadyTimeout, DefaultReadyTimeout)
	}
	if compiled.NetworkName != networkNameFor(spec.RunID) {
		t.Errorf("network name = %q, want %q", compiled.NetworkName, networkNameFor(spec.RunID))
	}

	if len(fake.networks) != 1 || fake.networks[0].Name != networkNameFor(spec.RunID) {
		t.Errorf("created networks = %+v", fake.networks)
	}
	if len(fake.volumes) != 0 {
		t.Errorf("created volumes = %+v, want none: storage is a bounded tmpfs", fake.volumes)
	}
}

// TestDefaultImageSpecIsDigestPinned checks the pinned reference, platform and
// digest constant.
func TestDefaultImageSpecIsDigestPinned(t *testing.T) {
	image := DefaultImageSpec()

	if image.Reference != "postgres:17-alpine" {
		t.Errorf("reference = %q, want postgres:17-alpine", image.Reference)
	}
	if image.Platform != "linux/amd64" {
		t.Errorf("platform = %q, want linux/amd64", image.Platform)
	}
	if image.ExpectedDigest != serviceImageDigest {
		t.Errorf("expected digest = %q, want %q", image.ExpectedDigest, serviceImageDigest)
	}
	if err := validateImageSpec(image); err != nil {
		t.Errorf("validateImageSpec(DefaultImageSpec) = %v", err)
	}
	if _, _, _, err := oci.ParsePlatform(image.Platform); err != nil {
		t.Errorf("ParsePlatform: %v", err)
	}
}

// TestDerivedNamesAreDeterministicAndDistinct checks that names are derived from
// the run ID, stable across calls, and distinct across runs.
func TestDerivedNamesAreDeterministicAndDistinct(t *testing.T) {
	first, second := "run_0123456789abcdef", "run_fedcba9876543210"

	if got := networkNameFor(first); got != networkNameFor(first) {
		t.Errorf("network name is not deterministic: %q vs %q", got, networkNameFor(first))
	}
	if got := containerNameFor(first); got != containerNameFor(first) {
		t.Errorf("container name is not deterministic: %q vs %q", got, containerNameFor(first))
	}
	if got := databaseNameFor(first); got != databaseNameFor(first) {
		t.Errorf("database name is not deterministic: %q vs %q", got, databaseNameFor(first))
	}

	for _, derived := range []struct{ label, a, b string }{
		{"network", networkNameFor(first), networkNameFor(second)},
		{"container", containerNameFor(first), containerNameFor(second)},
		{"database", databaseNameFor(first), databaseNameFor(second)},
	} {
		if derived.a == derived.b {
			t.Errorf("%s names collide across runs: %q", derived.label, derived.a)
		}
	}

	// Every derived name is a valid Docker resource name.
	for _, name := range []string{
		networkNameFor(first),
		containerNameFor(first),
	} {
		if err := validateResourceName("derived name", name); err != nil {
			t.Errorf("validateResourceName(%q) = %v", name, err)
		}
	}
}

// TestDatabaseNameSanitization checks that a run ID is sanitized into a valid
// PostgreSQL identifier: lowercase, digits and underscores, starting with a
// letter, at most 63 bytes.
func TestDatabaseNameSanitization(t *testing.T) {
	cases := []struct {
		runID string
		want  string
	}{
		{"run_0123456789abcdef", "db_run_0123456789abcdef"},
		{"UPPER-Case.Run", "db_upper_case_run"},
		{"run\x00id", "db_run_id"},
		{"run with spaces", "db_run_with_spaces"},
		{strings.Repeat("a", 80), "db_" + strings.Repeat("a", 60)},
		{"run_あ", "db_run__"},
	}

	for _, testCase := range cases {
		got := databaseNameFor(testCase.runID)
		if got != testCase.want {
			t.Errorf("databaseNameFor(%q) = %q, want %q", testCase.runID, got, testCase.want)
		}
		if len(got) > maxDatabaseName {
			t.Errorf("databaseNameFor(%q) = %q, exceeds %d bytes", testCase.runID, got, maxDatabaseName)
		}
		if got == "" {
			t.Fatalf("databaseNameFor(%q) is empty", testCase.runID)
		}
		first := got[0]
		if first < 'a' || first > 'z' {
			t.Errorf("databaseNameFor(%q) = %q, must start with a lowercase letter", testCase.runID, got)
		}
		for _, letter := range got {
			if (letter < 'a' || letter > 'z') && (letter < '0' || letter > '9') && letter != '_' {
				t.Errorf("databaseNameFor(%q) = %q, has invalid character %q", testCase.runID, got, letter)
			}
		}
	}
}

// TestCredentialGeneration checks the length, the alphabet, and per-run
// uniqueness.
func TestCredentialGeneration(t *testing.T) {
	seen := make(map[string]int, 64)
	for i := 0; i < 64; i++ {
		generated, err := credentialSource()
		if err != nil {
			t.Fatalf("credentialSource: %v", err)
		}
		if len(generated.password) != credentialLength {
			t.Fatalf("password length = %d, want %d", len(generated.password), credentialLength)
		}
		for _, letter := range generated.password {
			if !strings.ContainsRune(credentialAlphabet, letter) {
				t.Fatalf("password %q has character %q outside the alphabet", generated.password, letter)
			}
		}
		seen[generated.password]++
	}

	if len(seen) < 60 {
		t.Errorf("distinct credentials = %d of 64 runs, want at least 60", len(seen))
	}
	for password, count := range seen {
		if count != 1 {
			t.Errorf("credential %q generated %d times", password, count)
		}
	}
}

// TestValidateReadyHost checks the accepted address forms.
func TestValidateReadyHost(t *testing.T) {
	for _, ok := range []string{"", "10.0.0.1", "172.17.0.2", "postgres", "db.example.com", "a-b.c-d.internal", "::1", "fe80::1"} {
		if err := validateReadyHost(ok); err != nil {
			t.Errorf("validateReadyHost(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"has space", "host;rm", "host://x", strings.Repeat("a", 254) + ".com"} {
		if err := validateReadyHost(bad); err == nil {
			t.Errorf("validateReadyHost(%q) = nil, want an error", bad)
		}
	}
}

// TestDialHostBracketsIPv6 checks the DSN host rendering.
func TestDialHostBracketsIPv6(t *testing.T) {
	cases := map[string]string{
		"10.0.0.1": "10.0.0.1",
		"postgres": "postgres",
		"::1":      "[::1]",
		"fe80::1":  "[fe80::1]",
		"[::1]":    "[::1]",
	}
	for host, want := range cases {
		if got := dialHost(host); got != want {
			t.Errorf("dialHost(%q) = %q, want %q", host, got, want)
		}
	}
}

// TestReadinessClassifiesOutcomes separates the three probe outcomes.
func TestReadinessClassifiesOutcomes(t *testing.T) {
	if got := classifyReady(nil); got != readyOutcomeReady {
		t.Errorf("classifyReady(nil) = %v, want ready", got)
	}
	if got := classifyReady(authFailure()); got != readyOutcomeAuth {
		t.Errorf("classifyReady(auth) = %v, want auth", got)
	}
	if got := classifyReady(connectionRefused()); got != readyOutcomeRetry {
		t.Errorf("classifyReady(connection refused) = %v, want retry", got)
	}
	if got := classifyReady(&pgconn.PgError{Code: "3D000"}); got != readyOutcomeRetry {
		t.Errorf("classifyReady(unknown database) = %v, want retry", got)
	}
	if got := classifyReady(&pgconn.PgError{Code: "57P03"}); got != readyOutcomeRetry {
		t.Errorf("classifyReady(server starting) = %v, want retry", got)
	}
	if !isAuthFailure(&pgconn.PgError{Code: "28000"}) {
		t.Error("isAuthFailure(28000) = false, want true")
	}
	if isAuthFailure(&pgconn.PgError{Code: "57P03"}) {
		t.Error("isAuthFailure(57P03) = true, want false")
	}
}

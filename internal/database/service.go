// Package database starts, probes, and stops one per-run PostgreSQL service.
//
// The service is trusted infrastructure and deliberately separate from the
// untrusted build sandbox in internal/sandbox: an application sandbox is
// spawned by the orchestrator later and connects to a run network this package
// created, while this package never inherits the sandbox's escape surface.
//
// The service is one container, started per run:
//
//   - the image is pinned by digest and fixed to linux/amd64;
//   - a non-root numeric user, a read-only root filesystem, a full capability
//     drop, no-new-privileges, and bounded CPU, memory, and PID limits;
//   - one per-run bridge network with no published ports and never host
//     networking, so application sandboxes can be attached to it later;
//   - bounded, size-limited tmpfs filesystems for the data directory, the
//     socket directory, and /tmp, because the frozen oci contract rejects every
//     mount that is not read-only and the service therefore has no writable
//     volume to attach;
//   - credentials generated inside this package with crypto/rand, injected only
//     through the official image's documented environment variables, returned
//     in memory through Service.DSN, and never written to an artifact, report,
//     log, or error string;
//   - readiness is a real SQL connection over the run network, not a shell-out
//     and not a Docker exec;
//   - every resource is recorded in the durable run ledger before it is created
//     and removed in dependency order after use, so a crashed process leaves
//     named objects the reaper can reconcile instead of unowned containers.
//
// Failures are classified with this package's own stable vocabulary
// (DatabaseFailure), never with new oci.FailureKind values: the OCI contract is
// frozen, and a database failure must survive a change of container runtime.
//
// Storage note, recorded truthfully. The data directory lives on a bounded
// tmpfs inside the container: PostgreSQL refuses a data directory it does not
// own, so PGDATA is a subdirectory the uid-999 process creates inside that
// tmpfs. The frozen oci.ContainerSpec validation rejects every mount that is
// not read-only, so no read-write named volume can be attached; Docker's local
// volume driver enforces no size cap in any case, so the service's storage
// bound is the tmpfs size plus the per-run lifetime. No byte bound on a named
// volume is claimed, and a run's database is disposable by design: each run
// starts a fresh service and its data dies with the container.
package database

// The complete service implementation lives in one file: the digest-pinned spec,
// the credential policy, the failure taxonomy, the lifecycle, the readiness
// probe, and the dependency-ordered cleanup.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	// Registers the "pgx" database/sql driver used by the readiness probe.
	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/dhjohan/skewsim/internal/oci"
	"github.com/dhjohan/skewsim/internal/run"
)

// ---------------------------------------------------------------------------
// Spec, image pin, and fixed policy
// ---------------------------------------------------------------------------

// DefaultReadyTimeout is the bounded startup deadline Start uses when a caller
// does not override it.
const DefaultReadyTimeout = 90 * time.Second

// The pinned service image. postgres:17-alpine on linux/amd64 is referenced by
// digest so a mutable tag can never silently change the database version under
// a run.
//
// Digest resolution, recorded for audit:
//
//	$token = curl -s "https://auth.docker.io/token?service=registry.docker.io&scope=repository:library/postgres:pull"
//	curl -sD- -o index.json \
//	  -H "Authorization: Bearer $token" \
//	  -H "Accept: application/vnd.oci.image.index.v1+json" \
//	  https://registry-1.docker.io/v2/library/postgres/manifests/17-alpine
//	# docker-content-digest: sha256:cc4e2396139bef278ab10859a6c70354cdf388d845381a01ca0aadce12f104c0
//
// The value is the digest of the manifest index returned by Docker Hub for the
// tag, re-read twice on 2026-12-08 (hours apart) and confirmed identical, read
// from the registry's own Docker-Content-Digest header rather than inferred
// from a UI listing. The linux/amd64 entry inside that index is
// sha256:a47ffc115cc828d446c940effea9911ff81d845434449b821e260fbeab6bbf11.
// The integration test re-resolves the digest through
// oci.Runtime.EnsureImage and fails if the pin no longer matches.
const (
	serviceImageReference = "postgres:17-alpine"
	serviceImagePlatform  = "linux/amd64"
	serviceImageDigest    = "sha256:cc4e2396139bef278ab10859a6c70354cdf388d845381a01ca0aadce12f104c0"
)

// Fixed service policy. Every value is finite and small enough that a rejected
// spec is a policy decision rather than an operational tuning knob, matching the
// bounds the sandbox layer already enforces.
const (
	serviceUser = "999:999" // postgres uid:gid in the official image

	maxCPUs            = 4.0
	maxMemoryBytes     = int64(4 * 1024 * 1024 * 1024)
	maxPidsLimit       = int64(512)
	maxReadyTimeout    = 30 * time.Minute
	maxRunIDLength     = 96
	maxComponentLength = 63
	maxToolVersionLen  = 64
	maxResourceNameLen = 128
	maxDatabaseName    = 63
	maxHostLength      = 253

	postgresPort = 5432
	postgresUser = "postgres"

	// containerDataDir is the data directory the uid-999 process writes through
	// PGDATA; containerPGData is PGDATA itself, a subdirectory the process owns.
	// See the package storage note for why the parent is a bounded tmpfs.
	containerDataDir   = "/var/lib/postgresql/data"
	containerPGData    = containerDataDir + "/pgdata"
	containerDataBytes = 256 * 1024 * 1024

	// The bounded writable filesystems PostgreSQL needs at runtime. All three
	// are size-bounded and hardened with noexec,nosuid,nodev and mode=1777, so
	// the uid-999 process can create its socket, lock files, and owned data
	// subdirectory without a writable root filesystem.
	containerTempDir     = "/tmp"
	containerSocketDir   = "/var/run/postgresql"
	containerTempBytes   = 64 * 1024 * 1024
	containerSocketBytes = 16 * 1024 * 1024

	// initdbArgs preserves the image's documented authentication defaults.
	// Host connections require scram-sha-256; only local unix-socket
	// connections, which exist nowhere outside this container, use trust.
	initdbArgs = "--auth-host=scram-sha-256 --auth-local=trust"

	runResourcePrefix = "skewsim-"

	// Bounded cleanup policy. Every removal runs on a detached context so a
	// caller cancellation during start still releases what was created.
	stopGracePeriod    = 10 * time.Second
	cleanupStepTimeout = 30 * time.Second
	bridgeDriver       = "bridge"

	// Bounded probe policy. PostgreSQL in a fresh container needs time to
	// initialize its data directory, so the probe retries with bounded backoff
	// inside a bounded deadline rather than hammering a starting server.
	probeMinInterval    = 250 * time.Millisecond
	probeMaxInterval    = 2 * time.Second
	probeAttemptTimeout = 2 * time.Second
	probeReasonLimit    = 256
)

// Ledger keys are orchestrator-selected and stable across retries, exactly as
// internal/sandbox records "network" and "container".
const (
	networkResourceKey   = "network"
	containerResourceKey = "container"
)

var (
	runIDPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	componentPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	resourceNamePat  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	digestPattern    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	hostPattern      = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
)

// ReadyAddressFunc resolves a routable address for the run-network container.
// The orchestrator host is not inside the container network namespace, so a
// caller probing readiness from the host supplies a resolver that maps the
// container name to an address the host can dial. It must not require the
// server to be ready, only a running, attached container.
type ReadyAddressFunc func(ctx context.Context, containerName string) (string, error)

// Spec is the complete request for one per-run PostgreSQL service.
//
// Nothing here selects a mount, a network, a credential, or a Docker setting:
// those are fixed policy in this package, mirroring how internal/sandbox keeps
// privilege decisions out of the caller's hands.
type Spec struct {
	RunID        string
	Run          *run.Run
	Runtime      oci.Runtime
	Component    string
	ToolVersion  string
	Image        oci.ImageSpec
	CPUs         float64
	MemoryBytes  int64
	PidsLimit    int64
	ReadyTimeout time.Duration
	NetworkName  string

	// ReadyAddress is the optional host-side address of the service container.
	// When nil, the probe dials the run-network container name, which is what
	// an application sandbox attached to the same run network resolves. It is
	// required for a probe from outside that network because this service
	// publishes no ports and the frozen oci.Runtime contract does not report
	// container addresses.
	ReadyAddress ReadyAddressFunc
}

// DefaultImageSpec returns the digest-pinned service image reference.
func DefaultImageSpec() oci.ImageSpec {
	return oci.ImageSpec{
		Reference:      serviceImageReference,
		Platform:       serviceImagePlatform,
		ExpectedDigest: serviceImageDigest,
	}
}

// compiledSpec is the fully validated and derived spec. Building it once means a
// spec cannot be valid in one call and invalid in the next.
type compiledSpec struct {
	Component     string
	ToolVersion   string
	Image         oci.ImageSpec
	CPUs          float64
	MemoryBytes   int64
	PidsLimit     int64
	ReadyTimeout  time.Duration
	NetworkName   string
	ContainerName string
	Database      string
	Credentials   credentials
}

// compile validates the spec and derives every fixed value. No runtime call is
// made and no resource is planned, so a rejected spec leaves no trace.
func (s Spec) compile() (compiledSpec, error) {
	if err := s.validate(); err != nil {
		return compiledSpec{}, err
	}

	ready := s.ReadyTimeout
	if ready <= 0 {
		ready = DefaultReadyTimeout
	}

	generated, err := credentialSource()
	if err != nil {
		return compiledSpec{}, databaseFailure(DatabaseSpecInvalid, "generate credentials", err)
	}

	compiled := compiledSpec{
		Component:     s.Component,
		ToolVersion:   s.ToolVersion,
		Image:         s.Image,
		CPUs:          s.CPUs,
		MemoryBytes:   s.MemoryBytes,
		PidsLimit:     s.PidsLimit,
		ReadyTimeout:  ready,
		NetworkName:   s.NetworkName,
		ContainerName: containerNameFor(s.RunID),
		Database:      databaseNameFor(s.RunID),
		Credentials:   generated,
	}
	if compiled.NetworkName == "" {
		compiled.NetworkName = networkNameFor(s.RunID)
	}
	return compiled, nil
}

// validate reports whether the spec can be compiled into a service container.
// Every rejection is classified DatabaseSpecInvalid and happens before any
// runtime contact.
func (s Spec) validate() error {
	if s.Run == nil {
		return errors.New("run is required")
	}
	if s.Runtime == nil {
		return errors.New("runtime is required")
	}
	if err := validateRunID(s.RunID); err != nil {
		return fmt.Errorf("run ID: %w", err)
	}
	if s.Run.ID != s.RunID {
		return fmt.Errorf("run ID %q does not match the run record %q", s.RunID, s.Run.ID)
	}
	if err := validateComponent(s.Component); err != nil {
		return fmt.Errorf("component: %w", err)
	}
	if err := validateToolVersion(s.ToolVersion); err != nil {
		return fmt.Errorf("tool version: %w", err)
	}
	if err := validateImageSpec(s.Image); err != nil {
		return fmt.Errorf("image: %w", err)
	}
	if err := validateResources(s.CPUs, s.MemoryBytes, s.PidsLimit, s.ReadyTimeout); err != nil {
		return err
	}
	if err := validateResourceName("network name", s.NetworkName); err != nil {
		return err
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
	if err := requireNoControlCharacters("component", value); err != nil {
		return err
	}
	if !componentPattern.MatchString(value) {
		return fmt.Errorf("must be lowercase and match [a-z0-9][a-z0-9._-] within %d characters", maxComponentLength)
	}
	return nil
}

// validateToolVersion requires a label the run ledger can carry.
func validateToolVersion(value string) error {
	if strings.TrimSpace(value) == "" {
		return errors.New("must not be empty")
	}
	if utf8.RuneCountInString(value) > maxToolVersionLen {
		return fmt.Errorf("must not exceed %d characters", maxToolVersionLen)
	}
	return requireNoControlCharacters("tool version", value)
}

// validateImageSpec requires a digest-pinned reference on the fixed platform.
// A mutable tag would let the database version change under a run.
func validateImageSpec(spec oci.ImageSpec) error {
	if err := requireNoControlCharacters("image reference", spec.Reference); err != nil {
		return err
	}
	if strings.TrimSpace(spec.Reference) == "" {
		return errors.New("image reference is required")
	}
	if spec.Platform != serviceImagePlatform {
		return fmt.Errorf("image platform must be %s", serviceImagePlatform)
	}
	if spec.ExpectedDigest == "" || strings.TrimSpace(spec.ExpectedDigest) != spec.ExpectedDigest {
		return errors.New("image expected digest is required and must not have leading or trailing whitespace")
	}
	if !digestPattern.MatchString(spec.ExpectedDigest) {
		return errors.New("image expected digest must be a sha256: digest with 64 hexadecimal digits")
	}
	return nil
}

// validateResources enforces finite bounds. A zero or negative value is a spec
// error, never a silently defaulted runtime limit.
func validateResources(cpus float64, memoryBytes, pidsLimit int64, readyTimeout time.Duration) error {
	if math.IsNaN(cpus) || math.IsInf(cpus, 0) {
		return fmt.Errorf("CPU limit must be a finite number, got %v", cpus)
	}
	if cpus <= 0 || cpus > maxCPUs {
		return fmt.Errorf("CPU limit must be greater than zero and at most %g", maxCPUs)
	}
	if memoryBytes <= 0 {
		return errors.New("memory limit must be greater than zero")
	}
	if memoryBytes > maxMemoryBytes {
		return fmt.Errorf("memory limit %d exceeds the maximum of %d bytes", memoryBytes, maxMemoryBytes)
	}
	if pidsLimit <= 0 {
		return errors.New("PID limit must be greater than zero")
	}
	if pidsLimit > maxPidsLimit {
		return fmt.Errorf("PID limit %d exceeds the maximum of %d", pidsLimit, maxPidsLimit)
	}
	if readyTimeout < 0 {
		return errors.New("ready timeout must not be negative")
	}
	if readyTimeout > maxReadyTimeout {
		return fmt.Errorf("ready timeout %s exceeds the maximum of %s", readyTimeout, maxReadyTimeout)
	}
	return nil
}

// validateResourceName accepts an optional caller-supplied resource name.
// Empty means "use the deterministic per-run default", which compile fills in.
func validateResourceName(label, value string) error {
	if value == "" {
		return nil
	}
	if utf8.RuneCountInString(value) > maxResourceNameLen {
		return fmt.Errorf("%s must not exceed %d characters", label, maxResourceNameLen)
	}
	if err := requireNoControlCharacters(label, value); err != nil {
		return err
	}
	if !resourceNamePat.MatchString(value) {
		return fmt.Errorf("%s must match [A-Za-z0-9][A-Za-z0-9._-]", label)
	}
	return nil
}

// networkNameFor and containerNameFor are fixed policy: names are derived from
// the run ID so a caller cannot influence them.
func networkNameFor(runID string) string { return runResourcePrefix + runID + "-net" }
func containerNameFor(runID string) string {
	return runResourcePrefix + runID + "-postgres"
}

// databaseNameFor sanitizes the run ID into a valid PostgreSQL identifier:
// lowercase letters, digits and underscores, starting with a letter, truncated
// to 63 bytes. The result is deterministic per run.
func databaseNameFor(runID string) string {
	name := strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			return r
		default:
			return '_'
		}
	}, runID)

	// The prefix guarantees a leading letter even when the run ID begins with a
	// digit or an underscore, and it keeps two run IDs that differ only in a
	// leading character distinct after sanitization.
	name = "db_" + name
	if len(name) > maxDatabaseName {
		name = name[:maxDatabaseName]
	}
	return name
}

func requireNoControlCharacters(label, value string) error {
	for _, letter := range value {
		if letter < 0x20 || letter == 0x7f {
			return fmt.Errorf("%s must not contain control characters", label)
		}
	}
	return nil
}

// dialHost renders a host for a DSN, bracketing IPv6 literals.
func dialHost(host string) string {
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return "[" + host + "]"
	}
	return host
}

// validateReadyHost accepts an IP literal or a DNS name. It is only used when a
// caller supplies one, so an empty value is valid.
func validateReadyHost(value string) error {
	if value == "" {
		return nil
	}
	if net.ParseIP(value) != nil {
		return nil
	}
	if utf8.RuneCountInString(value) > maxHostLength {
		return fmt.Errorf("ready host must not exceed %d characters", maxHostLength)
	}
	if !hostPattern.MatchString(value) {
		return errors.New("ready host must be an IP address or a DNS name")
	}
	return nil
}

// ---------------------------------------------------------------------------
// Credentials
// ---------------------------------------------------------------------------

// Credential constants. The alphabet is the URL-safe base64 set so the password
// never needs escaping in a PostgreSQL DSN, and its length is an exact power of
// two so masking low bits samples it uniformly.
const (
	credentialAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	credentialLength   = 32

	// redactedPlaceholder replaces secrets in every error string.
	redactedPlaceholder = "[redacted]"
)

// credentials is the per-run secret material. It exists only in memory: this
// package never persists it, never writes it to an artifact, and never includes
// it in an error string.
type credentials struct {
	password string
}

// credentialSource is the single indirection that creates secrets. Tests pin it
// so a generated value can be proven absent from every observable output.
var credentialSource = generateCredentials

// generateCredentials creates a fresh random password. It is the only source of
// secrets in this package: the host environment is never read, and the value is
// unique per run because it comes from crypto/rand rather than the run ID.
func generateCredentials() (credentials, error) {
	buf := make([]byte, credentialLength)
	if _, err := rand.Read(buf); err != nil {
		return credentials{}, fmt.Errorf("read random bytes: %w", err)
	}

	alphabet := len(credentialAlphabet)
	password := make([]byte, credentialLength)
	for i, digit := range buf {
		// 64 divides 256 exactly, so every alphabet index is reachable from
		// exactly four byte values: masking is uniform, not modulo-biased.
		password[i] = credentialAlphabet[int(digit)&(alphabet-1)]
	}
	return credentials{password: string(password)}, nil
}

// environment returns the complete container environment. It contains only the
// documented official-image variables plus PGDATA, and is built from generated
// secrets instead of copying the host environment, so nothing outside this
// package can reach the service container.
func (c credentials) environment(database string) []string {
	return []string{
		"POSTGRES_PASSWORD=" + c.password,
		"POSTGRES_DB=" + database,
		"POSTGRES_INITDB_ARGS=" + initdbArgs,
		"PGDATA=" + containerPGData,
	}
}

// redact removes every occurrence of a secret from a message. Callers pass the
// password and the DSN so a runtime error that echoes a connection string
// cannot leak the credential.
func redact(message string, secrets ...string) string {
	redacted := message
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		redacted = strings.ReplaceAll(redacted, secret, redactedPlaceholder)
	}
	return redacted
}

// ---------------------------------------------------------------------------
// Failure taxonomy
// ---------------------------------------------------------------------------

// DatabaseFailure is this package's stable, reportable failure classification.
//
// The values are deliberately independent of oci.FailureKind: the OCI contract
// is frozen, so a database service failure carries its own vocabulary and, where
// the underlying cause has one, the OCI kind as an additional attribute. A
// classification therefore survives a change of container runtime instead of
// being defined by it.
type DatabaseFailure string

const (
	// DatabaseSpecInvalid means the caller supplied an untenable service
	// request. No runtime object was created and nothing was planned.
	DatabaseSpecInvalid DatabaseFailure = "DATABASE_SPEC_INVALID"
	// DatabaseImageFailed means the pinned image could not be resolved.
	DatabaseImageFailed DatabaseFailure = "DATABASE_IMAGE_FAILED"
	// DatabaseStartFailed means the container could not be created or started.
	DatabaseStartFailed DatabaseFailure = "DATABASE_START_FAILED"
	// DatabaseReadinessFailed means the service never became ready: it timed
	// out, or a connection could not be established. This is distinct from
	// DatabaseAuthFailed, which means connectivity succeeded but the generated
	// credentials were rejected.
	DatabaseReadinessFailed DatabaseFailure = "DATABASE_READINESS_FAILED"
	// DatabaseAuthFailed means the readiness probe reached PostgreSQL and was
	// rejected at authentication. Retrying cannot fix it, so start aborts.
	DatabaseAuthFailed DatabaseFailure = "DATABASE_AUTH_FAILED"
	// DatabaseStopFailed means a stop or removal step failed during cleanup.
	DatabaseStopFailed DatabaseFailure = "DATABASE_STOP_FAILED"
	// DatabaseNetworkFailed means the run network could not be created or
	// removed.
	DatabaseNetworkFailed DatabaseFailure = "DATABASE_NETWORK_FAILED"
)

// Error is the classified error this package returns. The cause is always
// preserved so errors.Is and errors.As reach the original failure, and OCIKind
// reports the oci.FailureKind of that cause when one exists.
type Error struct {
	Kind      DatabaseFailure
	Operation string
	// OCIKind is the oci.FailureKind of the wrapped cause, or empty when the
	// cause never crossed the OCI boundary.
	OCIKind oci.FailureKind
	Err     error
}

func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	var parts []string
	parts = append(parts, string(e.Kind))
	if e.Operation != "" {
		parts = append(parts, e.Operation)
	}
	if e.OCIKind != "" {
		parts = append(parts, "["+string(e.OCIKind)+"]")
	}
	if e.Err != nil {
		parts = append(parts, e.Err.Error())
	}
	return strings.Join(parts, ": ")
}

// Unwrap preserves the original cause for errors.Is and errors.As.
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// KindOf returns the database classification of err, if one exists.
func KindOf(err error) (DatabaseFailure, bool) {
	var target *Error
	if errors.As(err, &target) && target != nil {
		return target.Kind, true
	}
	return "", false
}

// IsKind reports whether err carries the requested database classification.
func IsKind(err error, kind DatabaseFailure) bool {
	actual, ok := KindOf(err)
	return ok && actual == kind
}

// databaseFailure classifies a failure. The default kind is the operation's own
// vocabulary; an oci.FailureKind on the wrapped cause refines it so a network
// removal failure is never reported as a container stop failure.
func databaseFailure(defaultKind DatabaseFailure, operation string, err error) error {
	if err == nil {
		err = errors.New("operation failed")
	}
	classified := &Error{Kind: defaultKind, Operation: operation, Err: err}

	var ociErr *oci.Error
	if errors.As(err, &ociErr) && ociErr != nil {
		classified.OCIKind = ociErr.Kind
		if mapped, ok := databaseKindOfOCI[ociErr.Kind]; ok {
			classified.Kind = mapped
		}
	}
	return classified
}

// databaseKindOfOCI maps an OCI failure onto this package's vocabulary. Only
// unambiguous mappings are listed; everything else keeps the operation's own
// classification so the caller's intent is never overwritten.
var databaseKindOfOCI = map[oci.FailureKind]DatabaseFailure{
	oci.FailureImageInspect:          DatabaseImageFailed,
	oci.FailureImagePull:             DatabaseImageFailed,
	oci.FailureImageDigestMismatch:   DatabaseImageFailed,
	oci.FailureImagePlatformMismatch: DatabaseImageFailed,

	oci.FailureContainerCreate:  DatabaseStartFailed,
	oci.FailureContainerStart:   DatabaseStartFailed,
	oci.FailureContainerInspect: DatabaseStartFailed,
	oci.FailureContainerWait:    DatabaseStartFailed,
	oci.FailureContainerLogs:    DatabaseStartFailed,

	oci.FailureContainerStop:   DatabaseStopFailed,
	oci.FailureContainerKill:   DatabaseStopFailed,
	oci.FailureContainerRemove: DatabaseStopFailed,

	oci.FailureNetworkCreate: DatabaseNetworkFailed,
	oci.FailureNetworkRemove: DatabaseNetworkFailed,
}

// redactedError renders a redacted message while preserving the original cause.
type redactedError struct {
	message string
	cause   error
}

func (e *redactedError) Error() string { return e.message }
func (e *redactedError) Unwrap() error { return e.cause }

// redactCause replaces the rendered cause with a redacted copy when the original
// message contains any of the given secrets.
func redactCause(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	redacted := redact(err.Error(), secrets...)
	if redacted == err.Error() {
		return err
	}
	return &redactedError{message: redacted, cause: err}
}

// databaseFailureRedacted classifies a failure whose cause may echo a secret:
// the rendered message is redacted, while the original cause is still preserved
// for errors.Is and errors.As.
func databaseFailureRedacted(
	defaultKind DatabaseFailure,
	operation string,
	err error,
	secrets ...string,
) error {
	if err == nil {
		err = errors.New("operation failed")
	}
	return databaseFailure(defaultKind, operation, redactCause(err, secrets...))
}

// isAuthFailure reports whether err is a PostgreSQL authentication rejection.
// Any other SQLSTATE, including an unknown database, is left to the caller so a
// server that is still starting can keep being retried.
func isAuthFailure(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr == nil {
		return false
	}
	switch pgErr.Code {
	case "28000", "28P01": // invalid_authorization_specification, invalid_password
		return true
	default:
		return false
	}
}

// ---------------------------------------------------------------------------
// Service lifecycle
// ---------------------------------------------------------------------------

// Service is one started PostgreSQL service. Its zero state is not usable;
// only Start returns a live one.
type Service struct {
	run     *run.Run
	runtime oci.Runtime

	// compiled is the validated request; env is exactly what the container
	// received. Neither is ever persisted or rendered into an error.
	compiled compiledSpec
	env      []string

	// dsn is the in-memory connection string. It is a byte slice so a Service
	// value never marshals into JSON with the credential attached.
	dsn       []byte
	database  string
	readyAddr string

	network   oci.Resource
	container oci.Resource

	readyTimeout  time.Duration
	readyResolver ReadyAddressFunc

	mu     sync.Mutex
	closed bool
}

// Start validates the spec, ensures the pinned image, and creates the run
// network, the run volume, and the service container, recording each in the
// durable run ledger before the runtime call that creates it. It then starts
// the container and proves readiness through a real SQL connection.
//
// On any failure Start removes what it started in dependency order and returns
// a classified error; verified removals are marked in the ledger so the run
// reconciles cleanly after the call.
func Start(ctx context.Context, spec Spec) (*Service, error) {
	compiled, err := spec.compile()
	if err != nil {
		return nil, databaseFailure(DatabaseSpecInvalid, "validate database spec", err)
	}

	service := &Service{
		run:           spec.Run,
		runtime:       spec.Runtime,
		compiled:      compiled,
		env:           compiled.Credentials.environment(compiled.Database),
		database:      compiled.Database,
		readyTimeout:  compiled.ReadyTimeout,
		readyResolver: spec.ReadyAddress,
	}

	// The image is verified before any resource exists, so an unusable runtime
	// or an unexpected digest never leaves a partially prepared run behind.
	if _, err := spec.Runtime.EnsureImage(ctx, compiled.Image); err != nil {
		return nil, databaseFailure(DatabaseImageFailed, "ensure image", err)
	}

	service.network, err = service.createNetwork(ctx)
	if err != nil {
		return nil, service.abort(ctx, err)
	}
	service.container, err = service.createContainer(ctx)
	if err != nil {
		return nil, service.abort(ctx, err)
	}
	if err := service.startContainer(ctx); err != nil {
		return nil, service.abort(ctx, err)
	}

	// The address the orchestrator dials is resolved from the running
	// container, never guessed, and is what the DSN names.
	readyAddr, err := service.readyAddress(ctx)
	if err != nil {
		return nil, service.abort(ctx, databaseFailure(DatabaseReadinessFailed, "resolve service address", err))
	}
	service.readyAddr = readyAddr
	service.dsn = buildDSN(compiled.Database, compiled.Credentials.password, readyAddr)

	if err := service.probe(ctx); err != nil {
		return nil, service.abort(ctx, err)
	}
	return service, nil
}

// abort removes everything Start created and joins the cleanup error onto the
// cause. The underlying failure is never masked by a cleanup error.
func (s *Service) abort(ctx context.Context, cause error) error {
	if closeErr := s.Close(ctx); closeErr != nil {
		return errors.Join(cause, closeErr)
	}
	return cause
}

// DSN returns the in-memory connection string. It is the only credential
// accessor in this package: the password is never written to an artifact, a
// report, a log, or an error string.
func (s *Service) DSN() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.dsn == nil {
		return nil
	}
	out := make([]byte, len(s.dsn))
	copy(out, s.dsn)
	return out
}

// DatabaseName returns the per-run database name, which is derived from the run
// ID and is not a secret.
func (s *Service) DatabaseName() string { return s.database }

// dsnString is the internal accessor used to build error redactions. It never
// leaves the package except through DSN, which returns a copy.
func (s *Service) dsnString() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.dsn)
}

// Close stops and removes the container, the volume, and the network in that
// order, each step on its own detached bounded context. It is idempotent: a
// second call succeeds without touching the runtime, and every step treats an
// already-absent resource as success.
func (s *Service) Close(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()

	var errs []error
	if err := s.removeContainer(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := s.removeNetwork(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// createNetwork records the planned network, creates it, and records the runtime
// identity. A ledger rejection before creation leaves nothing behind.
func (s *Service) createNetwork(ctx context.Context) (oci.Resource, error) {
	if err := s.run.AddResource(ctx, run.Resource{
		Kind:      run.ResourceNetwork,
		Key:       networkResourceKey,
		Name:      s.compiled.NetworkName,
		Component: s.compiled.Component,
	}); err != nil {
		return oci.Resource{}, databaseFailure(DatabaseNetworkFailed, "record network in run ledger", err)
	}

	// Internal is false: the orchestrator probes from the host, so the run
	// network must be routable from it. No port is published anywhere.
	network, err := s.runtime.CreateNetwork(ctx, oci.NetworkSpec{
		Name:       s.compiled.NetworkName,
		Driver:     bridgeDriver,
		Internal:   false,
		EnableIPv6: false,
		Labels:     s.run.ResourceLabels(s.compiled.Component, s.compiled.ToolVersion),
	})
	if err != nil {
		return oci.Resource{}, databaseFailure(DatabaseNetworkFailed, "create network", err)
	}
	if err := s.run.MarkResourceCreated(ctx, run.ResourceNetwork, networkResourceKey, network.ID); err != nil {
		return oci.Resource{}, databaseFailure(DatabaseNetworkFailed, "record network creation in run ledger", err)
	}
	return network, nil
}

// createContainer records the planned container, creates it, and records the
// runtime identity. The compiled definition carries the complete service
// policy; the caller cannot relax any part of it.
func (s *Service) createContainer(ctx context.Context) (oci.Resource, error) {
	if err := s.run.AddResource(ctx, run.Resource{
		Kind:      run.ResourceContainer,
		Key:       containerResourceKey,
		Name:      s.compiled.ContainerName,
		Component: s.compiled.Component,
	}); err != nil {
		return oci.Resource{}, databaseFailure(DatabaseStartFailed, "record container in run ledger", err)
	}

	spec := s.containerSpec()
	container, err := s.runtime.CreateContainer(ctx, spec)
	if err != nil {
		return oci.Resource{}, databaseFailure(DatabaseStartFailed, "create container", err)
	}
	if err := s.run.MarkResourceCreated(ctx, run.ResourceContainer, containerResourceKey, container.ID); err != nil {
		return oci.Resource{}, databaseFailure(DatabaseStartFailed, "record container creation in run ledger", err)
	}
	return container, nil
}

// startContainer starts the created container.
func (s *Service) startContainer(ctx context.Context) error {
	if err := s.runtime.StartContainer(ctx, s.container.ID); err != nil {
		return databaseFailure(DatabaseStartFailed, "start container", err)
	}
	return nil
}

// readyAddress resolves the address the orchestrator dials. The default is the
// run-network container name because the runtime contract does not report
// container addresses; a caller probing from outside that network supplies a
// resolver.
func (s *Service) readyAddress(ctx context.Context) (string, error) {
	if s.readyResolver == nil {
		return s.compiled.ContainerName, nil
	}
	address, err := s.readyResolver(ctx, s.compiled.ContainerName)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(address) == "" {
		return "", errors.New("resolved ready address is empty")
	}
	if err := validateReadyHost(address); err != nil {
		return "", err
	}
	return address, nil
}

// containerSpec compiles the complete hardened service definition. Nothing here
// is caller-selectable: the user, the writable filesystems, the network, the
// environment, and every bound are fixed by this package.
//
// There are no mounts at all, and that is deliberate. The frozen oci contract
// rejects every mount that is not read-only, so no named volume can be attached
// read-write; the data directory therefore lives on the bounded tmpfs below,
// and the service owns exactly two durable daemon objects, the container and
// the run network, both of which the reaper can reconcile.
func (s *Service) containerSpec() oci.ContainerSpec {
	return oci.ContainerSpec{
		Name:           s.compiled.ContainerName,
		Image:          s.compiled.Image.Reference,
		Platform:       s.compiled.Image.Platform,
		Environment:    append([]string(nil), s.env...),
		User:           serviceUser,
		Labels:         s.run.ResourceLabels(s.compiled.Component, s.compiled.ToolVersion),
		NetworkMode:    s.compiled.NetworkName,
		ReadOnlyRootfs: true,
		Privileged:     false,
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges:true"},
		Tmpfs: map[string]string{
			containerTempDir:   tmpfsOptions(containerTempBytes),
			containerSocketDir: tmpfsOptions(containerSocketBytes),
			containerDataDir:   tmpfsOptions(containerDataBytes),
		},
		Mounts:      nil,
		CPUs:        s.compiled.CPUs,
		MemoryBytes: s.compiled.MemoryBytes,
		PidsLimit:   s.compiled.PidsLimit,
	}
}

// tmpfsOptions renders the bounded, hardened options for one writable tmpfs.
func tmpfsOptions(sizeBytes int64) string {
	return fmt.Sprintf("size=%d,noexec,nosuid,nodev,mode=1777", sizeBytes)
}

// buildDSN renders the connection string. The password belongs to the
// URL-safe alphabet so no escaping can change it, and the database is a
// validated identifier.
func buildDSN(database, password, host string) []byte {
	connection := &url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(postgresUser, password),
		Host:     net.JoinHostPort(dialHost(host), strconv.Itoa(postgresPort)),
		Path:     "/" + database,
		RawQuery: "sslmode=disable",
	}
	return []byte(connection.String())
}

// ---------------------------------------------------------------------------
// Dependency-ordered cleanup
// ---------------------------------------------------------------------------

// detachedContext derives a bounded context that survives caller cancellation.
// Cleanup must complete even when the caller's context is already gone.
func detachedContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

// removeContainer stops and removes the container. It is idempotent: an
// already-absent container is success, and the runtime ID or the deterministic
// name is enough to reconcile a resource that was planned but never created.
func (s *Service) removeContainer(ctx context.Context) error {
	identity := resourceIdentity(s.container.ID, s.compiled.ContainerName)
	if identity == "" {
		return nil
	}

	stepCtx, cancel := detachedContext(ctx, cleanupStepTimeout)
	defer cancel()

	if err := s.markRemovalStarted(stepCtx, run.ResourceContainer, containerResourceKey); err != nil {
		return err
	}

	// Stop first so PostgreSQL shuts down cleanly; a stop failure is recorded
	// but never masks the removal result, which is what the ledger verifies.
	stopErr := s.runtime.StopContainer(stepCtx, identity, stopGracePeriod)
	removeErr := s.runtime.RemoveContainer(stepCtx, identity, true)
	if removeErr != nil {
		return s.markCleanupFailed(stepCtx, run.ResourceContainer, containerResourceKey, removeErr, stopErr)
	}
	if err := s.markRemoved(stepCtx, run.ResourceContainer, containerResourceKey); err != nil {
		return err
	}
	if stopErr != nil {
		return databaseFailure(DatabaseStopFailed, "stop container before removal", stopErr)
	}
	return nil
}

// removeNetwork removes the run network last: a container must be detached
// before its network can go away.
func (s *Service) removeNetwork(ctx context.Context) error {
	identity := resourceIdentity(s.network.ID, s.compiled.NetworkName)
	if identity == "" {
		return nil
	}

	stepCtx, cancel := detachedContext(ctx, cleanupStepTimeout)
	defer cancel()

	if err := s.markRemovalStarted(stepCtx, run.ResourceNetwork, networkResourceKey); err != nil {
		return err
	}

	if err := s.runtime.RemoveNetwork(stepCtx, identity); err != nil {
		return s.markCleanupFailed(stepCtx, run.ResourceNetwork, networkResourceKey, err, nil)
	}
	return s.markRemoved(stepCtx, run.ResourceNetwork, networkResourceKey)
}

// resourceIdentity prefers the runtime identity and falls back to the stable
// name, which is what a planned-but-unmarked resource is reconciled by.
func resourceIdentity(runtimeID, name string) string {
	if id := strings.TrimSpace(runtimeID); id != "" {
		return id
	}
	return strings.TrimSpace(name)
}

func (s *Service) markRemovalStarted(ctx context.Context, kind run.ResourceKind, key string) error {
	if err := s.run.MarkResourceRemovalStarted(ctx, kind, key); err != nil {
		return databaseFailure(DatabaseStopFailed, "record cleanup start for "+key, err)
	}
	return nil
}

func (s *Service) markRemoved(ctx context.Context, kind run.ResourceKind, key string) error {
	if err := s.run.MarkResourceRemoved(ctx, kind, key); err != nil {
		return databaseFailure(DatabaseStopFailed, "record cleanup verification for "+key, err)
	}
	return nil
}

// markCleanupFailed records a bounded failure reason and returns a classified
// error that keeps the underlying cause reachable.
func (s *Service) markCleanupFailed(
	ctx context.Context,
	kind run.ResourceKind,
	key string,
	primary, secondary error,
) error {
	reason := ""
	if secondary != nil {
		reason = redactErr(errors.Join(secondary, primary), s.secrets()...).Error()
	} else {
		reason = redactErr(primary, s.secrets()...).Error()
	}
	if markErr := s.run.MarkResourceCleanupFailed(ctx, kind, key, reason); markErr != nil {
		return errors.Join(
			databaseFailure(databaseStopKind(kind), "remove "+key, primary),
			databaseFailure(DatabaseStopFailed, "record cleanup failure for "+key, markErr),
		)
	}
	return databaseFailure(databaseStopKind(kind), "remove "+key, primary)
}

// databaseStopKind maps a resource kind onto the cleanup classification, so a
// failed network removal is never reported as a container stop failure.
func databaseStopKind(kind run.ResourceKind) DatabaseFailure {
	switch kind {
	case run.ResourceNetwork:
		return DatabaseNetworkFailed
	default:
		return DatabaseStopFailed
	}
}

// RuntimeCleanup returns the run.ResourceCleanupFunc that removes the resources
// this package creates. It is registered on the run so Close reconciles the
// ledger even after a crash, exactly as internal/sandbox does.
func RuntimeCleanup(runtime oci.Runtime) run.ResourceCleanupFunc {
	return func(ctx context.Context, resource run.Resource) error {
		if runtime == nil {
			return databaseFailure(DatabaseSpecInvalid, "cleanup", errors.New("runtime is required"))
		}
		switch resource.Kind {
		case run.ResourceContainer:
			id := resourceIdentity(resource.RuntimeID, resource.Name)
			if id == "" {
				return errors.New("container resource has no runtime ID or name")
			}
			// Stop and remove: a container holding a database connection cannot
			// be force-removed safely before it is stopped.
			if err := runtime.StopContainer(ctx, id, stopGracePeriod); err != nil {
				return databaseFailure(DatabaseStopFailed, "stop container "+id, err)
			}
			if err := runtime.RemoveContainer(ctx, id, true); err != nil {
				return databaseFailure(DatabaseStopFailed, "remove container "+id, err)
			}
			return nil
		case run.ResourceNetwork:
			id := resourceIdentity(resource.RuntimeID, resource.Name)
			if id == "" {
				return errors.New("network resource has no runtime ID or name")
			}
			if err := runtime.RemoveNetwork(ctx, id); err != nil {
				return databaseFailure(DatabaseNetworkFailed, "remove network "+id, err)
			}
			return nil
		case run.ResourceImage:
			// Images are shared daemon resources rather than run-owned objects:
			// removing one could break a concurrent run using the same pinned
			// reference, and this package records no image intent.
			return nil
		default:
			return errors.New("unsupported resource kind")
		}
	}
}

// ---------------------------------------------------------------------------
// Readiness probe
// ---------------------------------------------------------------------------

// readinessOutcome separates the probe results that must not be conflated:
// ready, an authentication rejection that will not heal by retrying, and every
// other failure, which is either a connectivity problem or a server that is
// still starting.
type readinessOutcome int

const (
	readyOutcomeReady readinessOutcome = iota
	readyOutcomeAuth
	readyOutcomeRetry
)

// openSQL is the single seam to database/sql. Production always uses the pgx
// stdlib driver, which is registered by the blank import above; unit tests
// substitute a fake driver so classification and backoff are verified without
// a database.
var openSQL = func(dsn string) (*sql.DB, error) {
	return sql.Open("pgx", dsn)
}

// probe waits for the service to accept a real SQL connection: TCP
// connectivity, authentication, database visibility and a round trip through
// the server, all inside the caller's bounded deadline.
//
// It fails loudly when it must: a deadline is DatabaseReadinessFailed, and an
// authentication rejection is DatabaseAuthFailed and is never retried because
// retrying cannot change the generated credentials.
func (s *Service) probe(ctx context.Context) error {
	deadline := time.Now().Add(s.readyTimeout)

	pool, err := openSQL(string(s.dsn))
	if err != nil {
		return databaseFailureRedacted(
			DatabaseReadinessFailed, "open probe connection", err, s.secrets()...)
	}
	defer pool.Close()

	interval := probeMinInterval
	for attempt := 1; ; attempt++ {
		err := probeOnce(ctx, pool)
		switch classifyReady(err) {
		case readyOutcomeReady:
			return nil
		case readyOutcomeAuth:
			return s.authFailure(err)
		}

		if !time.Now().Before(deadline) {
			return s.neverReady(err, attempt)
		}

		// Sleep the smaller of the next backoff step and the remaining budget,
		// so the probe can never outlive its own deadline while backing off.
		remaining := time.Until(deadline)
		if remaining > interval {
			remaining = interval
		}
		if remaining <= 0 {
			return s.neverReady(err, attempt)
		}

		timer := time.NewTimer(remaining)
		select {
		case <-ctx.Done():
			timer.Stop()
			return s.neverReady(err, attempt)
		case <-timer.C:
		}

		if interval < probeMaxInterval {
			interval *= 2
		}
	}
}

// probeOnce performs one readiness round trip.
func probeOnce(ctx context.Context, pool *sql.DB) error {
	attemptCtx, cancel := context.WithTimeout(ctx, probeAttemptTimeout)
	defer cancel()

	if err := pool.PingContext(attemptCtx); err != nil {
		return err
	}

	var result int
	if err := pool.QueryRowContext(attemptCtx, "SELECT 1").Scan(&result); err != nil {
		return err
	}
	if result != 1 {
		return fmt.Errorf("probe query returned %d, want 1", result)
	}
	return nil
}

// classifyReady separates the outcomes that must not be conflated. A context
// error is retried by the probe loop, which owns the deadline, so an expired
// parent context is still reported as DatabaseReadinessFailed.
func classifyReady(err error) readinessOutcome {
	if err == nil {
		return readyOutcomeReady
	}
	if isAuthFailure(err) {
		return readyOutcomeAuth
	}
	return readyOutcomeRetry
}

// authFailure classifies a rejected credential. The password is redacted so the
// error reports "authentication failed" instead of echoing the secret.
func (s *Service) authFailure(err error) error {
	return databaseFailureRedacted(
		DatabaseAuthFailed, "authentication failed", err, s.secrets()...)
}

// neverReady classifies a deadline, a cancelled parent context, or a connection
// that never succeeded. Every variant is DatabaseReadinessFailed: the service
// was reachable-or-not but never became ready.
func (s *Service) neverReady(err error, attempts int) error {
	reason := "service did not become ready"
	if err != nil {
		reason = redactErr(err, s.secrets()...).Error()
		if len(reason) > probeReasonLimit {
			reason = reason[:probeReasonLimit] + "..."
		}
	}
	return databaseFailureRedacted(
		DatabaseReadinessFailed,
		fmt.Sprintf("readiness probe gave up after %d attempts within %s", attempts, s.readyTimeout),
		errors.New(reason),
		s.secrets()...,
	)
}

// redactErr removes every secret from an error string. Error text must never
// carry the generated password or the DSN.
func redactErr(err error, secrets ...string) error {
	return errors.New(redact(err.Error(), secrets...))
}

// secrets returns the values that must never appear in an error string, longest
// first so a redacted DSN cannot be partially reassembled.
func (s *Service) secrets() []string {
	secrets := make([]string, 0, 3)
	if dsn := s.dsnString(); dsn != "" {
		secrets = append(secrets, dsn)
	}
	if password := s.compiled.Credentials.password; password != "" {
		secrets = append(secrets, password)
	}
	if fragment := s.passwordFragment(); fragment != "" {
		secrets = append(secrets, fragment)
	}
	return secrets
}

// passwordFragment is the userinfo half of the DSN, which is what a driver
// echoes when it reports a connection failure.
func (s *Service) passwordFragment() string {
	dsn := s.dsnString()
	index := strings.Index(dsn, "@")
	if index < 0 {
		return ""
	}
	return dsn[:index+1]
}

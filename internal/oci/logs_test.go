package oci

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

// logFrame is a single frame of the Docker multiplexed log format.
type logFrame struct {
	stream  byte
	payload []byte
}

// multiplexedLogStream encodes frames using the Docker multiplexed log
// format: an 8-byte header holding the stream type and the big-endian
// payload length, followed by the payload itself.
func multiplexedLogStream(frames ...logFrame) []byte {
	var buf bytes.Buffer
	for _, frame := range frames {
		header := make([]byte, 8)
		header[0] = frame.stream
		binary.BigEndian.PutUint32(header[4:], uint32(len(frame.payload)))
		buf.Write(header)
		buf.Write(frame.payload)
	}
	return buf.Bytes()
}

// dockerRuntimeForServer returns a Docker runtime bound to a local HTTP test
// server that speaks the Docker Engine API.
func dockerRuntimeForServer(t *testing.T, handler http.Handler) *DockerRuntime {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	cli, err := client.New(
		client.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")),
		client.WithAPIVersion(client.MaxAPIVersion),
	)
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	t.Cleanup(func() {
		if err := cli.Close(); err != nil {
			t.Errorf("close client: %v", err)
		}
	})
	return &DockerRuntime{client: cli}
}

// roundTripperFunc adapts a function into an http.RoundTripper.
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// dockerRuntimeWithTransport returns a Docker runtime whose HTTP transport is
// supplied by the test.
func dockerRuntimeWithTransport(t *testing.T, transport http.RoundTripper) *DockerRuntime {
	t.Helper()
	cli, err := client.New(
		client.WithHost("tcp://127.0.0.1:1"),
		client.WithAPIVersion(client.MaxAPIVersion),
		client.WithHTTPClient(&http.Client{Transport: transport}),
	)
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	t.Cleanup(func() {
		if err := cli.Close(); err != nil {
			t.Errorf("close client: %v", err)
		}
	})
	return &DockerRuntime{client: cli}
}

func TestReadContainerLogsDemultiplexesStdoutAndStderr(t *testing.T) {
	var requestPath string
	var requestQuery string
	runtime := dockerRuntimeForServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestPath = r.URL.Path
		requestQuery = r.URL.RawQuery
		if !strings.HasSuffix(r.URL.Path, "/containers/container-1/logs") {
			t.Errorf("request path = %q, want container logs path", r.URL.Path)
		}
		if r.URL.Query().Get("stdout") != "1" || r.URL.Query().Get("stderr") != "1" {
			t.Errorf("request query = %q, want stdout and stderr enabled", r.URL.RawQuery)
		}
		w.Write(multiplexedLogStream(
			logFrame{stream: byte(stdcopy.Stdout), payload: []byte("hello stdout\n")},
			logFrame{stream: byte(stdcopy.Stderr), payload: []byte("hello stderr\n")},
		))
	}))

	logs, err := runtime.ReadContainerLogs(context.Background(), "container-1", LogOptions{MaxBytesPerStream: 1024})
	if err != nil {
		t.Fatalf("ReadContainerLogs: %v", err)
	}
	if requestPath == "" || requestQuery == "" {
		t.Fatal("daemon was not asked for container logs")
	}
	if got := string(logs.Stdout); got != "hello stdout\n" {
		t.Errorf("stdout = %q, want %q", got, "hello stdout\n")
	}
	if got := string(logs.Stderr); got != "hello stderr\n" {
		t.Errorf("stderr = %q, want %q", got, "hello stderr\n")
	}
	if logs.StdoutTruncated || logs.StderrTruncated {
		t.Errorf("unexpected truncation: stdout=%v stderr=%v", logs.StdoutTruncated, logs.StderrTruncated)
	}
}

func TestReadContainerLogsTruncatesEachStreamIndependently(t *testing.T) {
	long := bytes.Repeat([]byte("x"), 100)
	short := []byte("short")
	for _, test := range []struct {
		name          string
		stdout        []byte
		stderr        []byte
		wantStdout    string
		wantStderr    string
		wantStdoutCut bool
		wantStderrCut bool
	}{
		{
			name:          "stdout truncated",
			stdout:        long,
			stderr:        short,
			wantStdout:    string(long[:16]),
			wantStderr:    string(short),
			wantStdoutCut: true,
		},
		{
			name:          "stderr truncated",
			stdout:        short,
			stderr:        long,
			wantStdout:    string(short),
			wantStderr:    string(long[:16]),
			wantStderrCut: true,
		},
		{
			name:          "both truncated",
			stdout:        long,
			stderr:        long,
			wantStdout:    string(long[:16]),
			wantStderr:    string(long[:16]),
			wantStdoutCut: true,
			wantStderrCut: true,
		},
		{
			name:       "nothing truncated",
			stdout:     short,
			stderr:     short,
			wantStdout: string(short),
			wantStderr: string(short),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := dockerRuntimeForServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write(multiplexedLogStream(
					logFrame{stream: byte(stdcopy.Stdout), payload: test.stdout},
					logFrame{stream: byte(stdcopy.Stderr), payload: test.stderr},
				))
			}))

			logs, err := runtime.ReadContainerLogs(context.Background(), "container-1", LogOptions{MaxBytesPerStream: 16})
			if err != nil {
				t.Fatalf("ReadContainerLogs: %v", err)
			}
			if got := string(logs.Stdout); got != test.wantStdout {
				t.Errorf("stdout = %q, want %q", got, test.wantStdout)
			}
			if got := string(logs.Stderr); got != test.wantStderr {
				t.Errorf("stderr = %q, want %q", got, test.wantStderr)
			}
			if logs.StdoutTruncated != test.wantStdoutCut {
				t.Errorf("stdout truncated = %v, want %v", logs.StdoutTruncated, test.wantStdoutCut)
			}
			if logs.StderrTruncated != test.wantStderrCut {
				t.Errorf("stderr truncated = %v, want %v", logs.StderrTruncated, test.wantStderrCut)
			}
		})
	}
}

func TestReadContainerLogsRejectsInvalidInput(t *testing.T) {
	runtime := dockerRuntimeForServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("daemon was called for an invalid request")
	}))

	for _, test := range []struct {
		name string
		id   string
		opts LogOptions
	}{
		{name: "empty id", id: "", opts: LogOptions{MaxBytesPerStream: 16}},
		{name: "blank id", id: "   ", opts: LogOptions{MaxBytesPerStream: 16}},
		{name: "zero limit", id: "container-1", opts: LogOptions{MaxBytesPerStream: 0}},
		{name: "negative limit", id: "container-1", opts: LogOptions{MaxBytesPerStream: -1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := runtime.ReadContainerLogs(context.Background(), test.id, test.opts)
			if err == nil {
				t.Fatal("invalid log request was accepted")
			}
			if !IsKind(err, FailureContainerLogs) {
				t.Errorf("kind = %v, want %v", err, FailureContainerLogs)
			}
		})
	}
}

func TestReadContainerLogsClassifiesDaemonFailure(t *testing.T) {
	runtime := dockerRuntimeForServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"message":"log driver failure"}`)
	}))

	_, err := runtime.ReadContainerLogs(context.Background(), "container-1", LogOptions{MaxBytesPerStream: 16})
	if err == nil {
		t.Fatal("daemon failure was ignored")
	}
	if !IsKind(err, FailureContainerLogs) {
		t.Errorf("kind = %v, want %v", err, FailureContainerLogs)
	}
}

func TestReadContainerLogsNormalizesConnectionFailure(t *testing.T) {
	runtime := dockerRuntimeWithTransport(t, roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("dial docker socket: %w", os.ErrNotExist)
	}))

	_, err := runtime.ReadContainerLogs(context.Background(), "container-1", LogOptions{MaxBytesPerStream: 16})
	if err == nil {
		t.Fatal("connection failure was ignored")
	}
	if !IsKind(err, FailureRuntimeUnavailable) {
		t.Errorf("kind = %v, want %v", err, FailureRuntimeUnavailable)
	}
}

// recordingReadCloser reports whether the log stream was closed.
type recordingReadCloser struct {
	io.Reader
	closed bool
}

func (r *recordingReadCloser) Close() error {
	r.closed = true
	return nil
}

func TestReadContainerLogsClosesStream(t *testing.T) {
	body := &recordingReadCloser{Reader: bytes.NewReader(multiplexedLogStream(
		logFrame{stream: byte(stdcopy.Stdout), payload: []byte("done")},
	))}
	runtime := dockerRuntimeWithTransport(t, roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       body,
		}, nil
	}))

	logs, err := runtime.ReadContainerLogs(context.Background(), "container-1", LogOptions{MaxBytesPerStream: 16})
	if err != nil {
		t.Fatalf("ReadContainerLogs: %v", err)
	}
	if got := string(logs.Stdout); got != "done" {
		t.Errorf("stdout = %q, want %q", got, "done")
	}
	if !body.closed {
		t.Error("log stream was not closed")
	}
}

func TestDemultiplexContainerLogsSplitsStreams(t *testing.T) {
	stream := bytes.NewReader(multiplexedLogStream(
		logFrame{stream: byte(stdcopy.Stdout), payload: []byte("out-1")},
		logFrame{stream: byte(stdcopy.Stderr), payload: []byte("err-1")},
		logFrame{stream: byte(stdcopy.Stdout), payload: []byte("out-2")},
	))

	logs, err := demultiplexContainerLogs(stream, 64)
	if err != nil {
		t.Fatalf("demultiplexContainerLogs: %v", err)
	}
	if got := string(logs.Stdout); got != "out-1out-2" {
		t.Errorf("stdout = %q, want %q", got, "out-1out-2")
	}
	if got := string(logs.Stderr); got != "err-1" {
		t.Errorf("stderr = %q, want %q", got, "err-1")
	}
	if logs.StdoutTruncated || logs.StderrTruncated {
		t.Errorf("unexpected truncation: stdout=%v stderr=%v", logs.StdoutTruncated, logs.StderrTruncated)
	}
}

func TestDemultiplexContainerLogsReportsSystemError(t *testing.T) {
	stream := bytes.NewReader(multiplexedLogStream(
		logFrame{stream: byte(stdcopy.Stdout), payload: []byte("partial")},
		logFrame{stream: byte(stdcopy.Systemerr), payload: []byte("driver exploded")},
	))

	logs, err := demultiplexContainerLogs(stream, 64)
	if err == nil {
		t.Fatal("system error frame was ignored")
	}
	if got := string(logs.Stdout); got != "partial" {
		t.Errorf("stdout = %q, want %q", got, "partial")
	}
}

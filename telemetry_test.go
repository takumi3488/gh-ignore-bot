package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gqlgo/gqlgenc/clientv2"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"gh-ignore-bot/internal/githubgraphql"
	"gh-ignore-bot/internal/githubrest"
	"gh-ignore-bot/internal/telemetry"
)

// fakeCollector is an in-process OTLP/gRPC trace receiver.
type fakeCollector struct {
	coltracepb.UnimplementedTraceServiceServer
	mu       sync.Mutex
	requests []*coltracepb.ExportTraceServiceRequest
	headers  []metadata.MD
}

func (c *fakeCollector) Export(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	md, _ := metadata.FromIncomingContext(ctx)
	c.requests = append(c.requests, req)
	c.headers = append(c.headers, md)
	return &coltracepb.ExportTraceServiceResponse{}, nil
}

// statelessGQL wraps fakeGQL without its unsynchronized call counter.
type statelessGQL struct{ fake fakeGQL }

func (s statelessGQL) GetPullRequestAuthor(ctx context.Context, owner, name string, number int, _ ...clientv2.RequestInterceptor) (*githubgraphql.GetPullRequestAuthor, error) {
	f := s.fake
	return f.GetPullRequestAuthor(ctx, owner, name, number)
}

// newGitHub serves two pull request notifications with recognizable private
// values, and accepts marking them done.
func newGitHub(t *testing.T) *githubrest.Client {
	t.Helper()
	const url = "https://api.github.com/repos/secret-owner/secret-repo/pulls/1"
	threads := []githubrest.Thread{prThread("1", url), prThread("2", url)}
	for i := range threads {
		threads[i].Subject.Title = "secret-subject"
		threads[i].Repository.FullName = "secret-owner/secret-repo"
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_ = json.NewEncoder(w).Encode(threads)
	}))
	t.Cleanup(srv.Close)
	rest := githubrest.NewClient(srv.Client())
	rest.BaseURL = srv.URL
	return rest
}

func TestRunSpanExport(t *testing.T) {
	var lc net.ListenConfig
	lis, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	collector := &fakeCollector{}
	server := grpc.NewServer()
	coltracepb.RegisterTraceServiceServer(server, collector)
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://"+lis.Addr().String())
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-test-auth=dummy")
	t.Setenv("OTEL_SERVICE_NAME", "test-service")

	rest := newGitHub(t)
	cfg := config{bots: map[string]bool{"renovate": true}}
	shutdown := telemetry.Setup(t.Context())
	if err := run(t.Context(), cfg, rest, statelessGQL{fakeGQL{login: "renovate[bot]", title: "secret-title"}}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if err := run(t.Context(), cfg, rest, statelessGQL{fakeGQL{err: errors.New("secret-error-message")}}); err == nil {
		t.Fatal("expected error, got nil")
	}
	shutdown()

	collector.mu.Lock()
	defer collector.mu.Unlock()

	var spans []*tracepb.Span
	for i, req := range collector.requests {
		if got := collector.headers[i].Get("x-test-auth"); !slices.Equal(got, []string{"dummy"}) {
			t.Errorf("auth header = %v", got)
		}
		if payload := req.String(); strings.Contains(payload, "secret") {
			t.Errorf("payload leaks private values: %s", payload)
		}
		for _, rs := range req.ResourceSpans {
			service := ""
			for _, a := range rs.Resource.Attributes {
				if a.Key == "service.name" {
					service = a.Value.GetStringValue()
				}
			}
			if service != "test-service" {
				t.Errorf("service.name = %q", service)
			}
			for _, ss := range rs.ScopeSpans {
				spans = append(spans, ss.Spans...)
			}
		}
	}
	if len(spans) != 2 {
		t.Fatalf("got %d spans, want 2", len(spans))
	}

	want := []struct {
		status tracepb.Status_StatusCode
		attrs  map[string]int64
		keys   []string
	}{
		{
			status: tracepb.Status_STATUS_CODE_OK,
			attrs:  map[string]int64{"notifications.found": 2, "notifications.marked": 2, "notifications.skipped": 0, "notifications.failed": 0},
		},
		{
			status: tracepb.Status_STATUS_CODE_ERROR,
			attrs:  map[string]int64{"notifications.found": 2, "notifications.marked": 0, "notifications.skipped": 0, "notifications.failed": 2},
			keys:   []string{"error.type"},
		},
	}
	for i, span := range spans {
		w := want[i]
		if span.Name != "gh-ignore-bot.run" || span.Status.GetCode() != w.status || span.Status.GetMessage() != "" || len(span.Events) != 0 {
			t.Errorf("span %d = %v", i, span)
		}
		keys := slices.Sorted(slices.Values(append(slices.Collect(maps.Keys(w.attrs)), w.keys...)))
		var got []string
		for _, a := range span.Attributes {
			got = append(got, a.Key)
			if n, ok := w.attrs[a.Key]; ok && a.Value.GetIntValue() != n {
				t.Errorf("span %d %s = %d, want %d", i, a.Key, a.Value.GetIntValue(), n)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, keys) {
			t.Errorf("span %d attribute keys = %v, want %v", i, got, keys)
		}
	}
}

// An unreachable collector must neither fail the run nor hold up the exit.
func TestShutdownWithUnreachableCollector(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")

	start := time.Now()
	shutdown := telemetry.Setup(t.Context())
	err := run(t.Context(), config{bots: map[string]bool{"renovate": true}}, newGitHub(t), statelessGQL{fakeGQL{login: "someone-else"}})
	shutdown()
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Errorf("took %v, want the flush to be capped", elapsed)
	}
}

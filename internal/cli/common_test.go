package cli_test

import (
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	cli "model-proxy/internal/cli"
	"model-proxy/internal/cli/clitest"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/display"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestStatusGetReturnsExactNonSuccessResponse(t *testing.T) {
	original := cli.DaemonClient
	t.Cleanup(func() { cli.DaemonClient = original })

	bodyClosed := false
	cli.DaemonClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet {
			t.Fatalf("method = %q, want GET", req.Method)
		}
		if got, want := req.URL.String(), "http://daemon.test/api/status?detail=1"; got != want {
			t.Fatalf("URL = %q, want %q", got, want)
		}
		return &http.Response{
			StatusCode: http.StatusTeapot,
			Body: &trackingReadCloser{
				Reader: strings.NewReader("daemon says no"),
				closed: &bodyClosed,
			},
			Header: make(http.Header),
		}, nil
	})}

	body, status, err := cli.DaemonGet("http://daemon.test", "/api/status?detail=1")
	if err != nil {
		t.Fatalf("DaemonGet: %v", err)
	}
	if status != http.StatusTeapot {
		t.Fatalf("status = %d, want %d", status, http.StatusTeapot)
	}
	if got, want := string(body), "daemon says no"; got != want {
		t.Fatalf("body = %q, want %q", got, want)
	}
	if !bodyClosed {
		t.Fatal("response body was not closed")
	}
}

func TestStatusGetReturnsTransportError(t *testing.T) {
	original := cli.DaemonClient
	t.Cleanup(func() { cli.DaemonClient = original })

	wantErr := errors.New("transport unavailable")
	cli.DaemonClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, wantErr
	})}

	body, status, err := cli.DaemonGet("http://daemon.test", "/api/status")
	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want %v", err, wantErr)
	}
	if body != nil {
		t.Fatalf("body = %q, want nil", body)
	}
	if status != 0 {
		t.Fatalf("status = %d, want 0", status)
	}
}

func TestAppendSectionExactSeparators(t *testing.T) {
	var b strings.Builder
	cli.AppendSection(&b, "")
	cli.AppendSection(&b, "\n\n")
	cli.AppendSection(&b, "alpha\n\n")
	cli.AppendSection(&b, "beta")

	if got, want := b.String(), "alpha\n\nbeta\n\n"; got != want {
		t.Fatalf("AppendSection output = %q, want %q", got, want)
	}
}

func TestRenderScheduleExactOutput(t *testing.T) {
	originalColor := display.ColorEnabled
	display.SetColorEnabled(false)
	t.Cleanup(func() { display.SetColorEnabled(originalColor) })

	status := &cli.StatusResp{Schedule: cli.StatusSchedule{Models: map[string]cli.StatusRoute{
		"beta": {
			First:  "first-b",
			Pin:    "pin-b",
			Sticky: "sticky-b",
		},
		"alpha": {
			First:      "first-a",
			Pin:        "pin-a",
			PinExpires: "soon",
			Pools: []cli.StatusPool{
				{Parent: "pool-a", Accounts: 3, Available: 2},
			},
			Ordered: []cli.StatusOrdered{
				{Provider: "down", Tier: "burst", Surplus: -1.25, Priority: 7, Available: false, Peak: true},
				{Provider: "up", Tier: "steady", Surplus: 2.5, Priority: 1, Available: true},
			},
			Sticky:   "sticky-a",
			DwellRem: 12.4,
		},
	}}}

	got := strings.Split(cli.RenderSchedule(status), "\n")
	want := []string{
		"Schedule (2 routes)",
		"  alpha → first-a",
		"      pinned: pin-a (soon)",
		"      pool: pool-a (3 accounts, 2 available)",
		"      down" + strings.Repeat(" ", 11) + "burst" + strings.Repeat(" ", 10) + "surplus -1.25  p7 (unavailable) peak",
		"      up" + strings.Repeat(" ", 13) + "steady" + strings.Repeat(" ", 9) + "surplus +2.50  p1",
		"      sticky: sticky-a, 12s dwell left",
		"",
		"  beta → first-b",
		"      pinned: pin-b",
		"      sticky: sticky-b",
		"",
		"",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RenderSchedule lines:\n got: %#v\nwant: %#v", got, want)
	}
}

func TestRenderScheduleEmptyAndSingular(t *testing.T) {
	originalColor := display.ColorEnabled
	display.SetColorEnabled(false)
	t.Cleanup(func() { display.SetColorEnabled(originalColor) })

	if got := cli.RenderSchedule(&cli.StatusResp{}); got != "" {
		t.Fatalf("empty schedule = %q, want empty", got)
	}
	status := &cli.StatusResp{Schedule: cli.StatusSchedule{Models: map[string]cli.StatusRoute{
		"solo": {First: "only"},
	}}}
	if got, want := cli.RenderSchedule(status), "Schedule (1 route)\n  solo → only\n\n"; got != want {
		t.Fatalf("singular schedule = %q, want %q", got, want)
	}
}

type trackingReadCloser struct {
	io.Reader
	closed *bool
}

func (r *trackingReadCloser) Close() error {
	*r.closed = true
	return nil
}

// --- printAllModels: lists providers + models, respects filter ---

func TestPrintAllModels_AllProviders(t *testing.T) {
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"zhipu": {Provider: "zhipu", Models: []string{"glm-5.2", "glm-4.5"}},
		},
	}
	out := clitest.GrabStdout(t, func() { cli.PrintAllModels(cfg, "", nil, nil, nil) })
	if !strings.Contains(out, "zhipu") || !strings.Contains(out, "glm-5.2") || !strings.Contains(out, "glm-4.5") {
		t.Errorf("printAllModels missing content:\n%s", out)
	}
}

func TestPrintAllModels_Filter(t *testing.T) {
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"a": {Provider: "static", Models: []string{"m1"}},
			"b": {Provider: "static", Models: []string{"m2"}},
		},
	}
	out := clitest.GrabStdout(t, func() { cli.PrintAllModels(cfg, "a", nil, nil, nil) })
	if strings.Contains(out, "m2") {
		t.Errorf("filter should exclude m2:\n%s", out)
	}
	if !strings.Contains(out, "m1") {
		t.Errorf("filter should include m1:\n%s", out)
	}
}

func TestPrintAllModels_EmptyContext(t *testing.T) {
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"a": {Provider: "static", Models: []string{"m1"}}, // no meta → ctx/out shown as —
		},
	}
	out := clitest.GrabStdout(t, func() { cli.PrintAllModels(cfg, "", nil, nil, nil) })
	if !strings.Contains(out, "—") {
		t.Errorf("no metadata should show ctx/out as —:\n%s", out)
	}
}

// --- printAllModels: PROTOCOLS column from the probe matrix ---

func TestPrintAllModels_ProtocolsColumn(t *testing.T) {
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"zhipu": {Provider: "zhipu", Models: []string{"glm-5.2", "glm-4.5", "uncached"}},
		},
	}
	protocols := map[string]map[string]runtimewire.ModelProtocols{
		"zhipu": {
			"glm-5.2": {Chat: runtimewire.Yes, Anthropic: runtimewire.No, Responses: runtimewire.Yes},
			"glm-4.5": {Chat: runtimewire.No, Anthropic: runtimewire.No, Responses: runtimewire.No},
			// "uncached" has no entry -> "-"
		},
	}
	out := clitest.GrabStdout(t, func() { cli.PrintAllModels(cfg, "", nil, nil, protocols) })
	if !strings.Contains(out, "PROTOCOLS") {
		t.Errorf("printAllModels missing PROTOCOLS header:\n%s", out)
	}
	if !strings.Contains(out, "chat/resp") {
		t.Errorf("glm-5.2 should render chat/resp:\n%s", out)
	}
	if !strings.Contains(out, "none") {
		t.Errorf("glm-4.5 (all legs No) should render none:\n%s", out)
	}
	// The model without a caps entry renders "-" in the PROTOCOLS column.
	var uncachedLine string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "uncached") {
			uncachedLine = line
		}
	}
	if uncachedLine == "" {
		t.Fatalf("uncached row missing:\n%s", out)
	}
	if !strings.Contains(uncachedLine, "-") || strings.Contains(uncachedLine, "chat") || strings.Contains(uncachedLine, "none") {
		t.Errorf("uncached row should render '-' in PROTOCOLS, got: %q", uncachedLine)
	}
}

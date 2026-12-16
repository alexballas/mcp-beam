package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go2tv.app/mcp-beam/internal/domain"
)

type fakeLocalHardwareLister struct {
	timeoutMS          int
	includeUnreachable bool
	devices            []domain.Device
	err                error
	called             chan struct{}
	calledOnce         sync.Once
}

type fakeBeamController struct {
	mu            sync.Mutex
	beamReq       domain.BeamRequest
	beamResult    *domain.BeamResult
	beamErr       error
	stopReq       domain.StopRequest
	stopResult    *domain.StopResult
	stopErr       error
	playReq       domain.PlaybackControlRequest
	playResult    *domain.PlaybackControlResult
	playErr       error
	pauseReq      domain.PlaybackControlRequest
	pauseResult   *domain.PlaybackControlResult
	pauseErr      error
	seekReq       domain.SeekRequest
	seekResult    *domain.SeekResult
	seekErr       error
	statusReq     domain.StatusRequest
	statusResult  *domain.StatusResult
	statusErr     error
	beamBlock     <-chan struct{}
	beamCalled    chan struct{}
	beamOnce      sync.Once
	inspectReq    domain.InspectTorrentRequest
	inspectResult *domain.InspectTorrentResult
	inspectErr    error
	pairReq       domain.PairAirPlayRequest
	pairResult    *domain.PairAirPlayResult
	pairErr       error
}

func (f *fakeBeamController) InspectTorrent(ctx context.Context, req domain.InspectTorrentRequest) (*domain.InspectTorrentResult, error) {
	f.mu.Lock()
	f.inspectReq = req
	f.mu.Unlock()
	return f.inspectResult, f.inspectErr
}

func (f *fakeBeamController) BeamMedia(ctx context.Context, req domain.BeamRequest) (*domain.BeamResult, error) {
	f.mu.Lock()
	f.beamReq = req
	f.mu.Unlock()
	if f.beamCalled != nil {
		f.beamOnce.Do(func() { close(f.beamCalled) })
	}
	if f.beamBlock != nil {
		<-f.beamBlock
	}
	return f.beamResult, f.beamErr
}

func (f *fakeBeamController) StopBeaming(ctx context.Context, req domain.StopRequest) (*domain.StopResult, error) {
	f.mu.Lock()
	f.stopReq = req
	f.mu.Unlock()
	return f.stopResult, f.stopErr
}

func (f *fakeBeamController) PlayBeaming(ctx context.Context, req domain.PlaybackControlRequest) (*domain.PlaybackControlResult, error) {
	f.mu.Lock()
	f.playReq = req
	f.mu.Unlock()
	return f.playResult, f.playErr
}

func (f *fakeBeamController) PauseBeaming(ctx context.Context, req domain.PlaybackControlRequest) (*domain.PlaybackControlResult, error) {
	f.mu.Lock()
	f.pauseReq = req
	f.mu.Unlock()
	return f.pauseResult, f.pauseErr
}

func (f *fakeBeamController) SeekBeaming(ctx context.Context, req domain.SeekRequest) (*domain.SeekResult, error) {
	f.mu.Lock()
	f.seekReq = req
	f.mu.Unlock()
	return f.seekResult, f.seekErr
}

func (f *fakeBeamController) GetBeamingStatus(ctx context.Context, req domain.StatusRequest) (*domain.StatusResult, error) {
	f.mu.Lock()
	f.statusReq = req
	f.mu.Unlock()
	return f.statusResult, f.statusErr
}

func (f *fakeBeamController) PairAirPlay(ctx context.Context, req domain.PairAirPlayRequest) (*domain.PairAirPlayResult, error) {
	f.mu.Lock()
	f.pairReq = req
	f.mu.Unlock()
	return f.pairResult, f.pairErr
}

func (f *fakeLocalHardwareLister) ListLocalHardware(ctx context.Context, timeoutMS int, includeUnreachable bool) ([]domain.Device, error) {
	f.timeoutMS = timeoutMS
	f.includeUnreachable = includeUnreachable
	if f.called != nil {
		f.calledOnce.Do(func() { close(f.called) })
	}
	return f.devices, f.err
}

func TestInitializeAndToolsList(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{},
	})
	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
	})

	srv := New(input, output, Config{ServerName: "mcp-beam", ServerVersion: "1.0.0-test"})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 2 {
		t.Fatalf("expected 2 responses, got %d", len(responses))
	}

	if responses[0]["id"].(float64) != 1 {
		t.Fatalf("initialize response id mismatch: %#v", responses[0]["id"])
	}

	initResult := responses[0]["result"].(map[string]any)
	if initResult["protocolVersion"].(string) == "" {
		t.Fatal("protocolVersion must not be empty")
	}

	if responses[1]["id"].(float64) != 2 {
		t.Fatalf("tools/list response id mismatch: %#v", responses[1]["id"])
	}

	toolResult := responses[1]["result"].(map[string]any)
	tools := toolResult["tools"].([]any)
	if len(tools) != 9 {
		t.Fatalf("expected 9 tools, got %d", len(tools))
	}
}

func TestToolsListInputSchemasDoNotUseTopLevelCombinators(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      10,
		"method":  "tools/list",
	})

	srv := New(input, output, Config{})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}

	toolResult := responses[0]["result"].(map[string]any)
	tools := toolResult["tools"].([]any)
	for _, toolAny := range tools {
		tool := toolAny.(map[string]any)
		name := tool["name"].(string)
		schema := tool["inputSchema"].(map[string]any)
		for _, combinator := range []string{"oneOf", "anyOf", "allOf"} {
			if _, exists := schema[combinator]; exists {
				t.Fatalf("tool %q inputSchema must not include top-level %s", name, combinator)
			}
		}
	}
}

// TestSeekBeamingSchemaUsesSingleModeAndValue guards the model-facing contract:
// seek_beaming must expose a single discriminated mode+value pair rather than the
// old parallel position_seconds/position_percent/from_end_seconds/delta_seconds
// fields. The parallel fields invited models (e.g. GPT-5.5) to send all of them
// padded with zeros, which the handler rejected as multiple modes.
func TestSeekBeamingSchemaUsesSingleModeAndValue(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      11,
		"method":  "tools/list",
	})

	srv := New(input, output, Config{})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	tools := responses[0]["result"].(map[string]any)["tools"].([]any)

	var schema map[string]any
	for _, toolAny := range tools {
		tool := toolAny.(map[string]any)
		if tool["name"].(string) == "seek_beaming" {
			schema = tool["inputSchema"].(map[string]any)
			break
		}
	}
	if schema == nil {
		t.Fatal("seek_beaming tool not found")
	}

	props := schema["properties"].(map[string]any)
	for _, removed := range []string{"position_seconds", "position_percent", "from_end_seconds", "delta_seconds"} {
		if _, exists := props[removed]; exists {
			t.Fatalf("seek_beaming must not expose the parallel field %q", removed)
		}
	}

	modeProp, ok := props["mode"].(map[string]any)
	if !ok {
		t.Fatal("seek_beaming must expose a mode property")
	}
	enum, ok := modeProp["enum"].([]any)
	if !ok || len(enum) != 4 {
		t.Fatalf("mode enum must list the four seek modes, got %#v", modeProp["enum"])
	}
	if _, ok := props["value"].(map[string]any); !ok {
		t.Fatal("seek_beaming must expose a value property")
	}

	required, ok := schema["required"].([]any)
	if !ok {
		t.Fatalf("seek_beaming must require mode and value, got %#v", schema["required"])
	}
	got := map[string]bool{}
	for _, r := range required {
		got[r.(string)] = true
	}
	if !got["mode"] || !got["value"] {
		t.Fatalf("seek_beaming required must include mode and value, got %#v", required)
	}
}

func TestInitializeJSONLineRequest(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if _, err := input.Write(append(payload, '\n')); err != nil {
		t.Fatalf("write request: %v", err)
	}

	srv := New(input, output, Config{ServerName: "mcp-beam", ServerVersion: "1.0.0-test"})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 response line, got %d", len(lines))
	}

	resp := map[string]any{}
	if err := json.Unmarshal([]byte(lines[0]), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp["id"].(float64) != 1 {
		t.Fatalf("initialize response id mismatch: %#v", resp["id"])
	}
}

func TestInvalidJSONLineReturnsParseError(t *testing.T) {
	input := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":`)
	output := bytes.NewBuffer(nil)

	srv := New(input, output, Config{})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	line := strings.TrimSpace(output.String())
	if line == "" {
		t.Fatal("expected parse error response")
	}

	resp := map[string]any{}
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	errObj := resp["error"].(map[string]any)
	if errObj["code"].(float64) != -32700 {
		t.Fatalf("expected -32700, got %v", errObj["code"])
	}
}

func TestUnknownMethod(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      "abc",
		"method":  "does/not/exist",
	})

	srv := New(input, output, Config{})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}

	errObj := responses[0]["error"].(map[string]any)
	if errObj["code"].(float64) != -32601 {
		t.Fatalf("expected -32601, got %v", errObj["code"])
	}
}

func TestInvalidRequestJSONRPCVersion(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeRequest(t, input, map[string]any{
		"jsonrpc": "1.0",
		"id":      "badver",
		"method":  "tools/list",
	})

	srv := New(input, output, Config{})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}

	errObj := responses[0]["error"].(map[string]any)
	if errObj["code"].(float64) != -32600 {
		t.Fatalf("expected -32600, got %v", errObj["code"])
	}
}

func TestToolsCallListLocalHardware(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	lister := &fakeLocalHardwareLister{
		devices: []domain.Device{
			{ID: "dev_a", Name: "Bedroom TV", Protocol: "dlna"},
			{ID: "dev_b", Name: "Living Room TV", Protocol: "chromecast"},
		},
	}

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "list_local_hardware",
			"arguments": map[string]any{
				"timeout_ms":          3000,
				"include_unreachable": true,
			},
		},
	})

	srv := New(input, output, Config{LocalHardwareLister: lister})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}

	if responses[0]["id"].(float64) != 3 {
		t.Fatalf("tools/call response id mismatch: %#v", responses[0]["id"])
	}

	result := responses[0]["result"].(map[string]any)
	structured := result["structuredContent"].(map[string]any)
	devices := structured["devices"].([]any)
	if len(devices) != 2 {
		t.Fatalf("expected 2 devices, got %d", len(devices))
	}
	if lister.timeoutMS != 3000 {
		t.Fatalf("expected timeout 3000, got %d", lister.timeoutMS)
	}
	if !lister.includeUnreachable {
		t.Fatal("expected include_unreachable=true to be forwarded")
	}
}

func TestToolsCallListLocalHardwareAllowsMetaField(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	lister := &fakeLocalHardwareLister{
		devices: []domain.Device{
			{ID: "dev_a", Name: "Bedroom TV", Protocol: "dlna"},
		},
	}

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      30,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "list_local_hardware",
			"_meta": map[string]any{
				"progressToken": "tok_1",
			},
			"arguments": map[string]any{
				"timeout_ms":          3100,
				"include_unreachable": true,
			},
		},
	})

	srv := New(input, output, Config{LocalHardwareLister: lister})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	if responses[0]["error"] != nil {
		t.Fatalf("expected successful tools/call, got error: %#v", responses[0]["error"])
	}
	if lister.timeoutMS != 3100 {
		t.Fatalf("expected timeout 3100, got %d", lister.timeoutMS)
	}
	if !lister.includeUnreachable {
		t.Fatal("expected include_unreachable=true to be forwarded")
	}
}

func TestToolsCallListLocalHardwareSupportsFlattenedArguments(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	lister := &fakeLocalHardwareLister{
		devices: []domain.Device{
			{ID: "dev_a", Name: "Bedroom TV", Protocol: "dlna"},
		},
	}

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      31,
		"method":  "tools/call",
		"params": map[string]any{
			"name":                "list_local_hardware",
			"timeout_ms":          3200,
			"include_unreachable": true,
		},
	})

	srv := New(input, output, Config{LocalHardwareLister: lister})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	if responses[0]["error"] != nil {
		t.Fatalf("expected successful tools/call, got error: %#v", responses[0]["error"])
	}
	if lister.timeoutMS != 3200 {
		t.Fatalf("expected timeout 3200, got %d", lister.timeoutMS)
	}
	if !lister.includeUnreachable {
		t.Fatal("expected include_unreachable=true to be forwarded")
	}
}

func TestToolsCallListLocalHardwareClientFixtureMatrix(t *testing.T) {
	type fixture struct {
		Name    string         `json:"name"`
		Request map[string]any `json:"request"`
		Expect  struct {
			TimeoutMS          int  `json:"timeout_ms"`
			IncludeUnreachable bool `json:"include_unreachable"`
		} `json:"expect"`
	}

	entries, err := os.ReadDir("testdata/client-fixtures")
	if err != nil {
		t.Fatalf("read fixture dir: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("expected at least one client fixture")
	}

	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}

		path := filepath.Join("testdata/client-fixtures", entry.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read fixture %s: %v", path, err)
		}

		var f fixture
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatalf("unmarshal fixture %s: %v", path, err)
		}

		t.Run(f.Name, func(t *testing.T) {
			input := bytes.NewBuffer(nil)
			output := bytes.NewBuffer(nil)
			lister := &fakeLocalHardwareLister{
				devices: []domain.Device{
					{ID: "dev_a", Name: "Living Room TV", Protocol: "chromecast"},
				},
			}

			writeRequest(t, input, f.Request)

			srv := New(input, output, Config{LocalHardwareLister: lister})
			if err := srv.Run(context.Background()); err != nil {
				t.Fatalf("run server: %v", err)
			}

			responses := readResponses(t, output.Bytes())
			if len(responses) != 1 {
				t.Fatalf("expected 1 response, got %d", len(responses))
			}
			if responses[0]["error"] != nil {
				t.Fatalf("expected successful tools/call, got error: %#v", responses[0]["error"])
			}

			if lister.timeoutMS != f.Expect.TimeoutMS {
				t.Fatalf("expected timeout %d, got %d", f.Expect.TimeoutMS, lister.timeoutMS)
			}
			if lister.includeUnreachable != f.Expect.IncludeUnreachable {
				t.Fatalf("expected include_unreachable=%t, got %t", f.Expect.IncludeUnreachable, lister.includeUnreachable)
			}
		})
	}
}

func TestToolsCallListLocalHardwareInvalidParams(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	lister := &fakeLocalHardwareLister{}

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "list_local_hardware",
			"arguments": map[string]any{
				"timeout_ms": 99,
			},
		},
	})

	srv := New(input, output, Config{LocalHardwareLister: lister})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}

	errObj := responses[0]["error"].(map[string]any)
	if errObj["code"].(float64) != -32602 {
		t.Fatalf("expected -32602, got %v", errObj["code"])
	}
}

func TestToolsCallBeamMedia(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	controller := &fakeBeamController{
		beamResult: &domain.BeamResult{
			OK:          true,
			SessionID:   "sess_123",
			DeviceID:    "dev_1",
			MediaURL:    "http://127.0.0.1:3500/media",
			Transcoding: false,
			Warnings:    []string{},
		},
	}

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "beam_media",
			"arguments": map[string]any{
				"source":        "/tmp/video.mp4",
				"target_device": "dev_1",
				"transcode":     "never",
				"start_seconds": 42,
			},
		},
	})

	srv := New(input, output, Config{BeamController: controller})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	result := responses[0]["result"].(map[string]any)
	structured := result["structuredContent"].(map[string]any)
	if structured["session_id"].(string) != "sess_123" {
		t.Fatalf("unexpected session_id: %v", structured["session_id"])
	}

	if controller.beamReq.Source != "/tmp/video.mp4" {
		t.Fatalf("unexpected source forwarded: %s", controller.beamReq.Source)
	}
	if controller.beamReq.TargetDevice != "dev_1" {
		t.Fatalf("unexpected target forwarded: %s", controller.beamReq.TargetDevice)
	}
	if controller.beamReq.Transcode != "never" {
		t.Fatalf("unexpected transcode forwarded: %s", controller.beamReq.Transcode)
	}
	if controller.beamReq.StartSeconds == nil || *controller.beamReq.StartSeconds != 42 {
		t.Fatalf("unexpected start_seconds forwarded: %#v", controller.beamReq.StartSeconds)
	}
}

func TestToolsCallBeamMediaInvalidStartSeconds(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      85,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "beam_media",
			"arguments": map[string]any{
				"source":        "/tmp/video.mp4",
				"target_device": "dev_1",
				"start_seconds": -2,
			},
		},
	})

	srv := New(input, output, Config{BeamController: &fakeBeamController{}})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	errObj := responses[0]["error"].(map[string]any)
	if errObj["code"].(float64) != -32602 {
		t.Fatalf("expected -32602, got %v", errObj["code"])
	}
}

func TestToolsCallCanRunConcurrently(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	releaseBeam := make(chan struct{})
	beamCalled := make(chan struct{})
	listCalled := make(chan struct{})

	controller := &fakeBeamController{
		beamResult: &domain.BeamResult{
			OK:          true,
			SessionID:   "sess_slow",
			DeviceID:    "dev_slow",
			MediaURL:    "http://127.0.0.1:3500/media",
			Transcoding: false,
		},
		beamBlock:  releaseBeam,
		beamCalled: beamCalled,
	}
	lister := &fakeLocalHardwareLister{
		devices: []domain.Device{
			{ID: "dev_a", Name: "Kitchen TV", Protocol: "dlna"},
		},
		called: listCalled,
	}

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      81,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "beam_media",
			"arguments": map[string]any{
				"source":        "/tmp/video.mp4",
				"target_device": "dev_slow",
				"transcode":     "never",
			},
		},
	})
	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      82,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "list_local_hardware",
			"arguments": map[string]any{
				"timeout_ms": 1200,
			},
		},
	})

	srv := New(input, output, Config{
		LocalHardwareLister: lister,
		BeamController:      controller,
	})

	runDone := make(chan error, 1)
	go func() {
		runDone <- srv.Run(context.Background())
	}()

	select {
	case <-beamCalled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("beam_media was not called")
	}

	select {
	case <-listCalled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("list_local_hardware did not execute while beam_media was blocked")
	}

	close(releaseBeam)

	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("run server: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not finish after releasing blocked beam call")
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 2 {
		t.Fatalf("expected 2 responses, got %d", len(responses))
	}

	seen := map[int]bool{}
	for _, resp := range responses {
		id := int(resp["id"].(float64))
		seen[id] = true
	}
	if !seen[81] || !seen[82] {
		t.Fatalf("expected responses for ids 81 and 82, got %+v", seen)
	}
}

func TestConcurrentToolCallsPreserveProtocolEra(t *testing.T) {
	for _, tc := range []struct {
		name   string
		modern bool
		err    error
	}{
		{name: "modern_success", modern: true},
		{name: "legacy_success"},
		{name: "modern_error", modern: true, err: &domain.ToolError{Code: "FILE_NOT_FOUND", Message: "missing media"}},
		{name: "legacy_error", err: &domain.ToolError{Code: "FILE_NOT_FOUND", Message: "missing media"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := &bytes.Buffer{}
			called := make(chan struct{})
			release := make(chan struct{})
			controller := &fakeBeamController{
				beamResult: &domain.BeamResult{OK: true, SessionID: "sess_slow", DeviceID: "dev_slow"},
				beamErr:    tc.err,
				beamCalled: called,
				beamBlock:  release,
			}
			srv := New(&bytes.Buffer{}, output, Config{
				ServerName:     "mcp-beam",
				ServerVersion:  "1.0.0-test",
				BeamController: controller,
			})
			var releaseOnce sync.Once
			releaseCall := func() { releaseOnce.Do(func() { close(release) }) }
			t.Cleanup(func() {
				releaseCall()
				srv.inflightTools.Wait()
			})

			callParams := map[string]any{
				"name": "beam_media",
				"arguments": map[string]any{
					"source":        "/tmp/media.mkv",
					"target_device": "dev_slow",
				},
			}
			if tc.modern {
				callParams["_meta"] = modernMeta()
			}
			call, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0", "id": "slow", "method": "tools/call", "params": callParams,
			})
			if err != nil {
				t.Fatalf("marshal tool call: %v", err)
			}
			if err := srv.handle(context.Background(), call); err != nil {
				t.Fatalf("handle tool call: %v", err)
			}
			select {
			case <-called:
			case <-time.After(time.Second):
				t.Fatal("tool call did not start")
			}

			// Finish a request from the other era while the tool call is blocked.
			listParams := map[string]any{}
			if !tc.modern {
				listParams["_meta"] = modernMeta()
			}
			list, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0", "id": "later", "method": "tools/list", "params": listParams,
			})
			if err != nil {
				t.Fatalf("marshal tools/list: %v", err)
			}
			if err := srv.handle(context.Background(), list); err != nil {
				t.Fatalf("handle tools/list: %v", err)
			}
			releaseCall()
			srv.inflightTools.Wait()

			responses := readResponses(t, output.Bytes())
			if len(responses) != 2 {
				t.Fatalf("expected two responses, got %d", len(responses))
			}
			for i, response := range responses {
				id, modern := "later", !tc.modern
				if i == 1 {
					id, modern = "slow", tc.modern
				}
				if response["id"] != id {
					t.Fatalf("expected response for %q, got %#v", id, response)
				}
				result, ok := response["result"].(map[string]any)
				if !ok {
					t.Fatalf("expected result for %q, got %#v", id, response)
				}
				if modern {
					if result["resultType"] != "complete" {
						t.Fatalf("modern response for %q must retain resultType: %#v", id, result)
					}
					meta, ok := result["_meta"].(map[string]any)
					if !ok {
						t.Fatalf("modern response for %q must retain server identity: %#v", id, result)
					}
					info, ok := meta[metaServerInfo].(map[string]any)
					if !ok || info["name"] != "mcp-beam" || info["version"] != "1.0.0-test" {
						t.Fatalf("unexpected server identity for %q: %#v", id, meta)
					}
				} else {
					for _, field := range modernOnlyResultFields {
						if _, exists := result[field]; exists {
							t.Fatalf("legacy response for %q must omit %q: %#v", id, field, result)
						}
					}
				}
				if id == "slow" {
					isError, _ := result["isError"].(bool)
					if isError != (tc.err != nil) {
						t.Fatalf("unexpected tool error status: %#v", result)
					}
				}
			}
		})
	}
}

func TestToolsCallBeamMediaJSONLine(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	controller := &fakeBeamController{
		beamResult: &domain.BeamResult{
			OK:          true,
			SessionID:   "sess_json_1",
			DeviceID:    "dev_json_1",
			MediaURL:    "http://127.0.0.1:3500/media",
			Transcoding: false,
			Warnings:    []string{},
		},
	}

	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      55,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "beam_media",
			"arguments": map[string]any{
				"source":        "/tmp/video.mp4",
				"target_device": "dev_json_1",
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if _, err := input.Write(append(payload, '\n')); err != nil {
		t.Fatalf("write request: %v", err)
	}

	srv := New(input, output, Config{BeamController: controller})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 response line, got %d", len(lines))
	}
	resp := map[string]any{}
	if err := json.Unmarshal([]byte(lines[0]), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp["id"].(float64) != 55 {
		t.Fatalf("tools/call response id mismatch: %#v", resp["id"])
	}
	result := resp["result"].(map[string]any)
	structured := result["structuredContent"].(map[string]any)
	if structured["session_id"].(string) != "sess_json_1" {
		t.Fatalf("unexpected session_id: %v", structured["session_id"])
	}
}

func TestToolsCallBeamMediaStructuredLog(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	logOutput := bytes.NewBuffer(nil)
	logger := slog.New(slog.NewJSONHandler(logOutput, nil))

	controller := &fakeBeamController{
		beamResult: &domain.BeamResult{
			OK:          true,
			SessionID:   "sess_123",
			DeviceID:    "dev_1",
			MediaURL:    "http://127.0.0.1:3500/media",
			Transcoding: false,
			Warnings:    []string{},
		},
	}

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      10,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "beam_media",
			"arguments": map[string]any{
				"source":        "/tmp/video.mp4",
				"target_device": "dev_1",
			},
		},
	})

	srv := New(input, output, Config{BeamController: controller, Logger: logger})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(logOutput.String()), "\n")
	var logEntry map[string]any
	for _, line := range lines {
		candidate := map[string]any{}
		if err := json.Unmarshal([]byte(line), &candidate); err != nil {
			t.Fatalf("unmarshal log line: %v", err)
		}
		if candidate["msg"] == "mcp_call" {
			logEntry = candidate
			break
		}
	}
	if len(logEntry) == 0 {
		t.Fatalf("missing mcp_call log entry; got %d total log line(s)", len(lines))
	}

	if logEntry["level"] != "INFO" {
		t.Fatalf("expected INFO level, got %v", logEntry["level"])
	}
	if logEntry["method"] != "beam_media" {
		t.Fatalf("unexpected method: %v", logEntry["method"])
	}
	if logEntry["device_id"] != "dev_1" {
		t.Fatalf("unexpected device_id: %v", logEntry["device_id"])
	}
	if logEntry["session_id"] != "sess_123" {
		t.Fatalf("unexpected session_id: %v", logEntry["session_id"])
	}
	if _, ok := logEntry["duration_ms"]; !ok {
		t.Fatal("expected duration_ms field")
	}
	if logEntry["error_code"] != "" {
		t.Fatalf("expected empty error_code, got %v", logEntry["error_code"])
	}
}

func TestToolsCallStopBeaming(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	controller := &fakeBeamController{
		stopResult: &domain.StopResult{
			OK:               true,
			StoppedSessionID: "sess_123",
			DeviceID:         "dev_1",
		},
	}

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "stop_beaming",
			"arguments": map[string]any{
				"session_id": "sess_123",
			},
		},
	})

	srv := New(input, output, Config{BeamController: controller})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	result := responses[0]["result"].(map[string]any)
	structured := result["structuredContent"].(map[string]any)
	if structured["stopped_session_id"].(string) != "sess_123" {
		t.Fatalf("unexpected stopped_session_id: %v", structured["stopped_session_id"])
	}
	if controller.stopReq.SessionID != "sess_123" {
		t.Fatalf("unexpected stop request session: %s", controller.stopReq.SessionID)
	}
}

func TestToolsCallStopBeamingJSONLine(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	controller := &fakeBeamController{
		stopResult: &domain.StopResult{
			OK:               true,
			StoppedSessionID: "sess_json_stop",
			DeviceID:         "dev_json_stop",
		},
	}

	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      77,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "stop_beaming",
			"arguments": map[string]any{
				"session_id": "sess_json_stop",
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if _, err := input.Write(append(payload, '\n')); err != nil {
		t.Fatalf("write request: %v", err)
	}

	srv := New(input, output, Config{BeamController: controller})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 response line, got %d", len(lines))
	}
	resp := map[string]any{}
	if err := json.Unmarshal([]byte(lines[0]), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp["id"].(float64) != 77 {
		t.Fatalf("tools/call response id mismatch: %#v", resp["id"])
	}
	result := resp["result"].(map[string]any)
	structured := result["structuredContent"].(map[string]any)
	if structured["stopped_session_id"].(string) != "sess_json_stop" {
		t.Fatalf("unexpected stopped_session_id: %v", structured["stopped_session_id"])
	}
}

func TestToolsCallGetBeamingStatus(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	position := 42.0
	duration := 300.0
	controller := &fakeBeamController{
		statusResult: &domain.StatusResult{
			OK:              true,
			SessionID:       "sess_status_1",
			DeviceID:        "dev_1",
			DeviceName:      "Living Room",
			Protocol:        "chromecast",
			State:           "playing",
			PositionSeconds: &position,
			DurationSeconds: &duration,
			Title:           "movie.mp4",
			ContentType:     "video/mp4",
			MediaURL:        "http://127.0.0.1:3500/media.mp4",
			Transcoding:     false,
		},
	}

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      88,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "get_beaming_status",
			"arguments": map[string]any{
				"session_id": "sess_status_1",
			},
		},
	})

	srv := New(input, output, Config{BeamController: controller})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	result := responses[0]["result"].(map[string]any)
	structured := result["structuredContent"].(map[string]any)
	if structured["session_id"].(string) != "sess_status_1" {
		t.Fatalf("unexpected session_id: %v", structured["session_id"])
	}
	if structured["state"].(string) != "playing" {
		t.Fatalf("unexpected state: %v", structured["state"])
	}
	if structured["title"].(string) != "movie.mp4" {
		t.Fatalf("unexpected title: %v", structured["title"])
	}
	if structured["content_type"].(string) != "video/mp4" {
		t.Fatalf("unexpected content_type: %v", structured["content_type"])
	}
	if structured["position_seconds"].(float64) != 42 {
		t.Fatalf("unexpected position_seconds: %v", structured["position_seconds"])
	}
	if structured["duration_seconds"].(float64) != 300 {
		t.Fatalf("unexpected duration_seconds: %v", structured["duration_seconds"])
	}
	if controller.statusReq.SessionID != "sess_status_1" {
		t.Fatalf("unexpected status request session: %s", controller.statusReq.SessionID)
	}
}

func TestToolsCallGetBeamingStatusInvalidParams(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      89,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "get_beaming_status",
			"arguments": map[string]any{},
		},
	})

	srv := New(input, output, Config{BeamController: &fakeBeamController{}})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	errObj := responses[0]["error"].(map[string]any)
	if errObj["code"].(float64) != -32602 {
		t.Fatalf("expected -32602, got %v", errObj["code"])
	}
}

func TestToolsCallPlayBeaming(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	controller := &fakeBeamController{
		playResult: &domain.PlaybackControlResult{
			OK:        true,
			SessionID: "sess_play_1",
			DeviceID:  "dev_1",
			State:     "playing",
		},
	}

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      90,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "play_beaming",
			"arguments": map[string]any{
				"session_id": "sess_play_1",
			},
		},
	})

	srv := New(input, output, Config{BeamController: controller})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	result := responses[0]["result"].(map[string]any)
	structured := result["structuredContent"].(map[string]any)
	if structured["session_id"].(string) != "sess_play_1" {
		t.Fatalf("unexpected session_id: %v", structured["session_id"])
	}
	if structured["state"].(string) != "playing" {
		t.Fatalf("unexpected state: %v", structured["state"])
	}
	if controller.playReq.SessionID != "sess_play_1" {
		t.Fatalf("unexpected play request session: %s", controller.playReq.SessionID)
	}
}

func TestToolsCallPauseBeaming(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	controller := &fakeBeamController{
		pauseResult: &domain.PlaybackControlResult{
			OK:        true,
			SessionID: "sess_pause_1",
			DeviceID:  "dev_1",
			State:     "paused",
		},
	}

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      91,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "pause_beaming",
			"arguments": map[string]any{
				"target_device": "dev_1",
			},
		},
	})

	srv := New(input, output, Config{BeamController: controller})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	result := responses[0]["result"].(map[string]any)
	structured := result["structuredContent"].(map[string]any)
	if structured["session_id"].(string) != "sess_pause_1" {
		t.Fatalf("unexpected session_id: %v", structured["session_id"])
	}
	if structured["state"].(string) != "paused" {
		t.Fatalf("unexpected state: %v", structured["state"])
	}
	if controller.pauseReq.TargetDevice != "dev_1" {
		t.Fatalf("unexpected pause request target: %s", controller.pauseReq.TargetDevice)
	}
}

func TestToolsCallPauseBeamingInvalidParams(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      92,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "pause_beaming",
			"arguments": map[string]any{},
		},
	})

	srv := New(input, output, Config{BeamController: &fakeBeamController{}})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	errObj := responses[0]["error"].(map[string]any)
	if errObj["code"].(float64) != -32602 {
		t.Fatalf("expected -32602, got %v", errObj["code"])
	}
}

func TestToolsCallSeekBeaming(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	duration := 1800.0
	controller := &fakeBeamController{
		seekResult: &domain.SeekResult{
			OK:                      true,
			SessionID:               "sess_seek_1",
			DeviceID:                "dev_1",
			PositionSeconds:         95,
			RequestedMode:           "absolute_seconds",
			ResolvedPositionSeconds: 95,
			DurationSeconds:         &duration,
		},
	}

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      66,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "seek_beaming",
			"arguments": map[string]any{
				"session_id": "sess_seek_1",
				"mode":       "absolute_seconds",
				"value":      95,
			},
		},
	})

	srv := New(input, output, Config{BeamController: controller})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	result := responses[0]["result"].(map[string]any)
	structured := result["structuredContent"].(map[string]any)
	if structured["session_id"].(string) != "sess_seek_1" {
		t.Fatalf("unexpected session_id: %v", structured["session_id"])
	}
	if int(structured["position_seconds"].(float64)) != 95 {
		t.Fatalf("unexpected position_seconds: %v", structured["position_seconds"])
	}
	if controller.seekReq.SessionID != "sess_seek_1" {
		t.Fatalf("unexpected seek request session: %s", controller.seekReq.SessionID)
	}
	if controller.seekReq.PositionSeconds == nil || *controller.seekReq.PositionSeconds != 95 {
		t.Fatalf("unexpected seek request position: %#v", controller.seekReq.PositionSeconds)
	}
	if structured["requested_mode"].(string) != "absolute_seconds" {
		t.Fatalf("unexpected requested_mode: %v", structured["requested_mode"])
	}
	if int(structured["resolved_position_seconds"].(float64)) != 95 {
		t.Fatalf("unexpected resolved_position_seconds: %v", structured["resolved_position_seconds"])
	}
	if int(structured["duration_seconds"].(float64)) != 1800 {
		t.Fatalf("unexpected duration_seconds: %v", structured["duration_seconds"])
	}
}

func TestToolsCallSeekBeamingInvalidParams(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      67,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "seek_beaming",
			"arguments": map[string]any{
				"session_id": "sess_seek_1",
				"mode":       "absolute_seconds",
				"value":      -1,
			},
		},
	})

	srv := New(input, output, Config{BeamController: &fakeBeamController{}})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}

	errObj := responses[0]["error"].(map[string]any)
	if errObj["code"].(float64) != -32602 {
		t.Fatalf("expected -32602, got %v", errObj["code"])
	}
}

func TestToolsCallSeekBeamingPercent(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	controller := &fakeBeamController{
		seekResult: &domain.SeekResult{
			OK:                      true,
			SessionID:               "sess_seek_pct",
			DeviceID:                "dev_1",
			PositionSeconds:         50,
			RequestedMode:           "percent",
			ResolvedPositionSeconds: 50,
		},
	}

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      68,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "seek_beaming",
			"arguments": map[string]any{
				"target_device": "dev_1",
				"mode":          "percent",
				"value":         25.0,
			},
		},
	})

	srv := New(input, output, Config{BeamController: controller})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	if controller.seekReq.PositionPercent == nil || *controller.seekReq.PositionPercent != 25 {
		t.Fatalf("unexpected seek request percent: %#v", controller.seekReq.PositionPercent)
	}
	if controller.seekReq.PositionSeconds != nil {
		t.Fatalf("expected no absolute seek value, got %#v", controller.seekReq.PositionSeconds)
	}
}

func TestToolsCallSeekBeamingFromEnd(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	controller := &fakeBeamController{
		seekResult: &domain.SeekResult{
			OK:                      true,
			SessionID:               "sess_seek_end",
			DeviceID:                "dev_1",
			PositionSeconds:         110,
			RequestedMode:           "from_end_seconds",
			ResolvedPositionSeconds: 110,
		},
	}

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      69,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "seek_beaming",
			"arguments": map[string]any{
				"session_id": "sess_seek_end",
				"mode":       "from_end_seconds",
				"value":      10,
			},
		},
	})

	srv := New(input, output, Config{BeamController: controller})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	if controller.seekReq.FromEndSeconds == nil || *controller.seekReq.FromEndSeconds != 10 {
		t.Fatalf("unexpected seek request from_end_seconds: %#v", controller.seekReq.FromEndSeconds)
	}
	if controller.seekReq.PositionSeconds != nil || controller.seekReq.PositionPercent != nil {
		t.Fatalf("expected only from_end seek mode, got %+v", controller.seekReq)
	}
}

func TestToolsCallSeekBeamingDelta(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	controller := &fakeBeamController{
		seekResult: &domain.SeekResult{
			OK:                      true,
			SessionID:               "sess_seek_delta",
			DeviceID:                "dev_1",
			PositionSeconds:         90,
			RequestedMode:           "delta_seconds",
			ResolvedPositionSeconds: 90,
		},
	}

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      86,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "seek_beaming",
			"arguments": map[string]any{
				"session_id": "sess_seek_delta",
				"mode":       "delta_seconds",
				"value":      -10,
			},
		},
	})

	srv := New(input, output, Config{BeamController: controller})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	if controller.seekReq.DeltaSeconds == nil || *controller.seekReq.DeltaSeconds != -10 {
		t.Fatalf("unexpected seek request delta_seconds: %#v", controller.seekReq.DeltaSeconds)
	}
	if controller.seekReq.PositionSeconds != nil || controller.seekReq.PositionPercent != nil || controller.seekReq.FromEndSeconds != nil {
		t.Fatalf("expected only delta seek mode, got %+v", controller.seekReq)
	}
}

func TestToolsCallSeekBeamingInvalidParamsMissingMode(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      70,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "seek_beaming",
			"arguments": map[string]any{
				"session_id": "sess_seek_1",
			},
		},
	})

	srv := New(input, output, Config{BeamController: &fakeBeamController{}})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	errObj := responses[0]["error"].(map[string]any)
	if errObj["code"].(float64) != -32602 {
		t.Fatalf("expected -32602, got %v", errObj["code"])
	}
}

func TestToolsCallSeekBeamingInvalidParamsUnknownMode(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      71,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "seek_beaming",
			"arguments": map[string]any{
				"session_id": "sess_seek_1",
				"mode":       "bananas",
				"value":      15,
			},
		},
	})

	srv := New(input, output, Config{BeamController: &fakeBeamController{}})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	errObj := responses[0]["error"].(map[string]any)
	if errObj["code"].(float64) != -32602 {
		t.Fatalf("expected -32602, got %v", errObj["code"])
	}
}

func TestToolsCallSeekBeamingInvalidParamsPercentOutOfRange(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      72,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "seek_beaming",
			"arguments": map[string]any{
				"session_id": "sess_seek_1",
				"mode":       "percent",
				"value":      140,
			},
		},
	})

	srv := New(input, output, Config{BeamController: &fakeBeamController{}})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	errObj := responses[0]["error"].(map[string]any)
	if errObj["code"].(float64) != -32602 {
		t.Fatalf("expected -32602, got %v", errObj["code"])
	}
}

func TestToolsCallStopBeamingInvalidParams(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "stop_beaming",
			"arguments": map[string]any{},
		},
	})

	srv := New(input, output, Config{BeamController: &fakeBeamController{}})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}

	errObj := responses[0]["error"].(map[string]any)
	if errObj["code"].(float64) != -32602 {
		t.Fatalf("expected -32602, got %v", errObj["code"])
	}
}

func TestToolsCallBeamMediaToolErrorIncludesDetails(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	controller := &fakeBeamController{
		beamErr: &domain.ToolError{
			Code:    "UNSUPPORTED_URL_PATTERN",
			Message: "localhost and loopback URL hosts are blocked by default",
			Limitations: []domain.Limitation{
				{Code: "URL_LOOPBACK_BLOCKED", Message: "blocked"},
			},
			SuggestedFixes: []string{"use a LAN URL"},
			Details: map[string]any{
				"host": "127.0.0.1",
			},
		},
	}

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      8,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "beam_media",
			"arguments": map[string]any{
				"source":        "http://127.0.0.1/video.mp4",
				"target_device": "dev_1",
				"transcode":     "never",
			},
		},
	})

	srv := New(input, output, Config{BeamController: controller})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}

	result := responses[0]["result"].(map[string]any)
	if !result["isError"].(bool) {
		t.Fatal("expected isError=true")
	}
	structured := result["structuredContent"].(map[string]any)
	errObj := structured["error"].(map[string]any)
	if errObj["code"].(string) != "UNSUPPORTED_URL_PATTERN" {
		t.Fatalf("unexpected error code: %v", errObj["code"])
	}
	details, ok := errObj["details"].(map[string]any)
	if !ok {
		t.Fatal("expected details object")
	}
	if details["host"].(string) != "127.0.0.1" {
		t.Fatalf("unexpected host detail: %v", details["host"])
	}
}

func TestDecodeStrictRejectsTrailingJSON(t *testing.T) {
	var payload struct {
		Value string `json:"value"`
	}

	err := decodeStrict(json.RawMessage(`{"value":"ok"}{"value":"extra"}`), &payload)
	if err == nil {
		t.Fatal("expected error for trailing JSON payload")
	}
}

// A client omitting `arguments` falls through to the flattening path, which
// must treat multi round-trip params as protocol-level rather than folding them
// into the tool's arguments and failing strict decoding.
func TestToolsCallIgnoresMultiRoundTripParamsWhenFlattening(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	lister := &fakeLocalHardwareLister{devices: []domain.Device{{ID: "dev-1", Name: "TV"}}}
	writeJSONLineRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":           "list_local_hardware",
			"inputResponses": map[string]any{"login": map[string]any{"action": "accept"}},
			"requestState":   "eyJsb2NhdGlvbiI6Ik5ldyBZb3JrIn0",
			"_meta":          modernMeta(),
		},
	})

	srv := New(input, output, Config{LocalHardwareLister: lister})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	if respErr, isError := responses[0]["error"]; isError {
		t.Fatalf("multi round-trip params must not be folded into arguments: %#v", respErr)
	}
	if responses[0]["result"].(map[string]any)["isError"] == true {
		t.Fatalf("expected a successful call: %#v", responses[0]["result"])
	}
}

func TestDecodeToolCallParamsSeparatesProtocolParamsFromArguments(t *testing.T) {
	params, err := decodeToolCallParams(json.RawMessage(
		`{"name":"seek_beaming","requestState":"abc","mode":"percent","value":50}`,
	))
	if err != nil {
		t.Fatalf("decode params: %v", err)
	}
	if params.Name != "seek_beaming" {
		t.Fatalf("name mismatch: %q", params.Name)
	}

	var arguments map[string]any
	if err := json.Unmarshal(params.Arguments, &arguments); err != nil {
		t.Fatalf("unmarshal arguments: %v", err)
	}
	if _, exists := arguments["requestState"]; exists {
		t.Fatalf("requestState must not appear in arguments: %#v", arguments)
	}
	if arguments["mode"] != "percent" || arguments["value"].(float64) != 50 {
		t.Fatalf("tool arguments must survive flattening: %#v", arguments)
	}
}

// modernMeta builds the per-request `_meta` a 2026-07-28 client sends.
func modernMeta() map[string]any {
	return map[string]any{
		"io.modelcontextprotocol/protocolVersion": "2026-07-28",
		"io.modelcontextprotocol/clientInfo": map[string]any{
			"name":    "test-client",
			"version": "1.0.0",
		},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}
}

func TestServerDiscoverReturnsModernResult(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeJSONLineRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      "discover-1",
		"method":  "server/discover",
		"params":  map[string]any{"_meta": modernMeta()},
	})

	srv := New(input, output, Config{ServerName: "mcp-beam", ServerVersion: "1.0.0-test"})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	if responses[0]["id"].(string) != "discover-1" {
		t.Fatalf("discover response id mismatch: %#v", responses[0]["id"])
	}

	result, ok := responses[0]["result"].(map[string]any)
	if !ok {
		t.Fatalf("expected result, got %#v", responses[0])
	}
	if result["resultType"].(string) != "complete" {
		t.Fatalf("resultType mismatch: %#v", result["resultType"])
	}

	versions := result["supportedVersions"].([]any)
	if len(versions) == 0 || versions[0].(string) != "2026-07-28" {
		t.Fatalf("supportedVersions must lead with the modern revision: %#v", versions)
	}

	capabilities := result["capabilities"].(map[string]any)
	if _, exists := capabilities["tools"]; !exists {
		t.Fatalf("capabilities must declare tools: %#v", capabilities)
	}

	// server/discover is a cacheable result: both hints are mandatory.
	if result["ttlMs"].(float64) <= 0 {
		t.Fatalf("ttlMs must be a positive freshness hint: %#v", result["ttlMs"])
	}
	if result["cacheScope"].(string) != "public" {
		t.Fatalf("cacheScope mismatch: %#v", result["cacheScope"])
	}

	meta := result["_meta"].(map[string]any)
	serverInfo := meta["io.modelcontextprotocol/serverInfo"].(map[string]any)
	if serverInfo["name"].(string) != "mcp-beam" || serverInfo["version"].(string) != "1.0.0-test" {
		t.Fatalf("serverInfo mismatch: %#v", serverInfo)
	}
}

func TestModernToolsListCarriesResultTypeAndCachingHints(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeJSONLineRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
		"params":  map[string]any{"_meta": modernMeta()},
	})

	srv := New(input, output, Config{ServerName: "mcp-beam", ServerVersion: "1.0.0-test"})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}

	result := responses[0]["result"].(map[string]any)
	if result["resultType"].(string) != "complete" {
		t.Fatalf("resultType mismatch: %#v", result["resultType"])
	}
	if len(result["tools"].([]any)) != 9 {
		t.Fatalf("expected 9 tools, got %d", len(result["tools"].([]any)))
	}
	if result["ttlMs"].(float64) <= 0 {
		t.Fatalf("ttlMs must be a positive freshness hint: %#v", result["ttlMs"])
	}
	if result["cacheScope"].(string) != "public" {
		t.Fatalf("cacheScope mismatch: %#v", result["cacheScope"])
	}
	if _, exists := result["_meta"].(map[string]any)["io.modelcontextprotocol/serverInfo"]; !exists {
		t.Fatalf("result _meta must carry serverInfo: %#v", result["_meta"])
	}
}

func TestModernToolsCallCarriesResultType(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	lister := &fakeLocalHardwareLister{devices: []domain.Device{{ID: "dev-1", Name: "TV"}}}
	writeJSONLineRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "list_local_hardware",
			"arguments": map[string]any{},
			"_meta":     modernMeta(),
		},
	})

	srv := New(input, output, Config{LocalHardwareLister: lister})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}

	result := responses[0]["result"].(map[string]any)
	if result["resultType"].(string) != "complete" {
		t.Fatalf("resultType mismatch: %#v", result["resultType"])
	}
	// tools/call is not a cacheable operation; hints must not appear.
	if _, exists := result["ttlMs"]; exists {
		t.Fatalf("tools/call result must not carry caching hints: %#v", result)
	}
}

// Tool execution errors are results, not protocol errors, so they carry the
// same modern envelope as a successful call.
func TestModernToolErrorResultCarriesResultType(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeJSONLineRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "does_not_exist",
			"arguments": map[string]any{},
			"_meta":     modernMeta(),
		},
	})

	srv := New(input, output, Config{})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}

	result := responses[0]["result"].(map[string]any)
	if result["resultType"].(string) != "complete" {
		t.Fatalf("resultType mismatch: %#v", result["resultType"])
	}
	if result["isError"] != true {
		t.Fatalf("expected isError: %#v", result)
	}
}

func TestUnsupportedProtocolVersionIsRejected(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	meta := modernMeta()
	meta["io.modelcontextprotocol/protocolVersion"] = "1900-01-01"
	writeJSONLineRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
		"params":  map[string]any{"_meta": meta},
	})

	srv := New(input, output, Config{})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}

	respErr := responses[0]["error"].(map[string]any)
	if respErr["code"].(float64) != -32022 {
		t.Fatalf("expected -32022, got %#v", respErr["code"])
	}

	data := respErr["data"].(map[string]any)
	if data["requested"].(string) != "1900-01-01" {
		t.Fatalf("data.requested mismatch: %#v", data["requested"])
	}
	supported := data["supported"].([]any)
	if len(supported) == 0 || supported[0].(string) != "2026-07-28" {
		t.Fatalf("data.supported must list the versions to retry with: %#v", supported)
	}
}

// A modern client that omits a required _meta field has sent a malformed
// request, regardless of which method it called.
func TestModernRequestMissingClientCapabilitiesIsInvalidParams(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeJSONLineRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
		"params": map[string]any{
			"_meta": map[string]any{
				"io.modelcontextprotocol/protocolVersion": "2026-07-28",
			},
		},
	})

	srv := New(input, output, Config{})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	if responses[0]["error"].(map[string]any)["code"].(float64) != -32602 {
		t.Fatalf("expected -32602, got %#v", responses[0]["error"])
	}
}

// server/discover exists only in the modern revision, so it is validated even
// when the client sends no _meta at all.
func TestServerDiscoverWithoutMetaIsInvalidParams(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeJSONLineRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "server/discover",
	})

	srv := New(input, output, Config{})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	if responses[0]["error"].(map[string]any)["code"].(float64) != -32602 {
		t.Fatalf("expected -32602, got %#v", responses[0]["error"])
	}
}

// The dual-era contract: a legacy client sends no _meta and must be served
// exactly as before, with the legacy handshake shape unchanged.
func TestLegacyInitializeIsUnaffectedByModernValidation(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{},
	})
	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
	})

	srv := New(input, output, Config{ServerName: "mcp-beam", ServerVersion: "1.0.0-test"})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 2 {
		t.Fatalf("expected 2 responses, got %d", len(responses))
	}

	initResult := responses[0]["result"].(map[string]any)
	if initResult["protocolVersion"].(string) != "2024-11-05" {
		t.Fatalf("legacy handshake must keep advertising its own revision: %#v", initResult["protocolVersion"])
	}
	// The legacy reply keeps serverInfo where its own revision puts it, and
	// gains none of the modern per-result fields.
	if _, exists := initResult["serverInfo"].(map[string]any); !exists {
		t.Fatalf("legacy initialize must carry top-level serverInfo: %#v", initResult)
	}
	if _, exists := initResult["resultType"]; exists {
		t.Fatalf("legacy initialize must not carry resultType: %#v", initResult)
	}

	if len(responses[1]["result"].(map[string]any)["tools"].([]any)) != 9 {
		t.Fatalf("legacy tools/list must still list every tool")
	}
}

// An `initialize` request selects legacy semantics even when it carries modern
// _meta, so it must never be answered with a modern result or a version error.
func TestInitializeWithModernMetaStillSelectsLegacySemantics(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	meta := modernMeta()
	meta["io.modelcontextprotocol/protocolVersion"] = "1900-01-01"
	writeJSONLineRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"_meta": meta},
	})

	srv := New(input, output, Config{ServerName: "mcp-beam", ServerVersion: "1.0.0-test"})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	if _, isError := responses[0]["error"]; isError {
		t.Fatalf("initialize must not be version-checked: %#v", responses[0])
	}
	if responses[0]["result"].(map[string]any)["protocolVersion"].(string) != "2024-11-05" {
		t.Fatalf("expected the legacy handshake reply: %#v", responses[0]["result"])
	}
}

func TestDecodeRequestMetaTreatsAbsentMetaAsLegacy(t *testing.T) {
	for name, params := range map[string]string{
		"absent params": "",
		"null params":   "null",
		"empty object":  "{}",
		"no meta key":   `{"name":"list_local_hardware"}`,
	} {
		t.Run(name, func(t *testing.T) {
			meta, err := decodeRequestMeta(json.RawMessage(params))
			if err != nil {
				t.Fatalf("decode meta: %v", err)
			}
			if meta.isModern() {
				t.Fatalf("expected legacy era for %q", params)
			}
		})
	}
}

// writeJSONLineRequest uses the newline-delimited framing the stdio binding
// defines. writeRequest exercises the legacy Content-Length framing instead.
func writeJSONLineRequest(t *testing.T, w io.Writer, req map[string]any) {
	t.Helper()

	payload, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if _, err := w.Write(append(payload, '\n')); err != nil {
		t.Fatalf("write payload: %v", err)
	}
}

func writeRequest(t *testing.T, w io.Writer, req map[string]any) {
	t.Helper()

	payload, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	if _, err := w.Write([]byte("Content-Length: ")); err != nil {
		t.Fatalf("write header: %v", err)
	}
	if _, err := w.Write([]byte(strconv.Itoa(len(payload)))); err != nil {
		t.Fatalf("write length: %v", err)
	}
	if _, err := w.Write([]byte("\r\n\r\n")); err != nil {
		t.Fatalf("write separator: %v", err)
	}
	if _, err := w.Write(payload); err != nil {
		t.Fatalf("write payload: %v", err)
	}
}

func readResponses(t *testing.T, output []byte) []map[string]any {
	t.Helper()

	reader := bufio.NewReader(bytes.NewReader(output))
	var responses []map[string]any
	for {
		msg, _, err := readMessage(reader)
		if err != nil {
			if err == io.EOF {
				break
			}
			t.Fatalf("read response: %v", err)
		}

		resp := map[string]any{}
		if err := json.Unmarshal(msg, &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		responses = append(responses, resp)
	}

	return responses
}

// modernOnlyResultFields are the fields the 2026-07-28 revision adds to results.
// A legacy client negotiated a revision that defines none of them, so none may
// appear in anything it is served after the `initialize` handshake.
var modernOnlyResultFields = []string{"resultType", "ttlMs", "cacheScope", "_meta"}

// After an `initialize` handshake selects legacy semantics, every later result
// must stay within the legacy revision's shape. Without era selection the send
// path stamps modern fields onto results regardless of who asked for them.
func TestLegacyEraResultsCarryNoModernFields(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{},
	})
	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
	})
	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "list_local_hardware",
			"arguments": map[string]any{},
		},
	})

	srv := New(input, output, Config{
		ServerName:          "mcp-beam",
		ServerVersion:       "1.0.0-test",
		LocalHardwareLister: &fakeLocalHardwareLister{},
	})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 3 {
		t.Fatalf("expected 3 responses, got %d", len(responses))
	}

	for _, response := range responses {
		result, ok := response["result"].(map[string]any)
		if !ok {
			t.Fatalf("expected a result, got %#v", response)
		}
		for _, field := range modernOnlyResultFields {
			if _, exists := result[field]; exists {
				t.Fatalf("legacy result for id %#v must not carry %q: %#v", response["id"], field, result)
			}
		}
	}

	// The legacy payloads themselves must survive intact.
	if len(responses[1]["result"].(map[string]any)["tools"].([]any)) != 9 {
		t.Fatalf("legacy tools/list must still list every tool")
	}
	if len(responses[2]["result"].(map[string]any)["content"].([]any)) == 0 {
		t.Fatalf("legacy tools/call must still carry content")
	}
}

// A legacy client that never sends `initialize` -- calling tools/list directly
// with no `_meta` -- is still an era-ambiguous request served under legacy
// semantics, so it must not be handed modern-only fields either.
func TestRequestWithoutMetaCarriesNoModernFields(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
	})

	srv := New(input, output, Config{ServerName: "mcp-beam", ServerVersion: "1.0.0-test"})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}

	result := responses[0]["result"].(map[string]any)
	if len(result["tools"].([]any)) != 9 {
		t.Fatalf("tools/list must list every tool: %#v", result)
	}
	if _, exists := result["resultType"]; exists {
		t.Fatalf("an era-ambiguous result must not carry resultType: %#v", result)
	}
}

// `server/discover` exists solely in the modern revision and always carries
// modern `_meta`, so it keeps its modern shape even on a process that has
// already answered a legacy `initialize`.
func TestServerDiscoverStaysModernAfterLegacyInitialize(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)

	writeJSONLineRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{},
	})
	writeJSONLineRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "server/discover",
		"params":  map[string]any{"_meta": modernMeta()},
	})

	srv := New(input, output, Config{ServerName: "mcp-beam", ServerVersion: "1.0.0-test"})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}

	responses := readResponses(t, output.Bytes())
	if len(responses) != 2 {
		t.Fatalf("expected 2 responses, got %d", len(responses))
	}

	discover := responses[1]["result"].(map[string]any)
	if discover["resultType"].(string) != "complete" {
		t.Fatalf("server/discover must stay modern: %#v", discover)
	}
	if discover["ttlMs"].(float64) <= 0 || discover["cacheScope"].(string) != "public" {
		t.Fatalf("server/discover must keep its cache hints: %#v", discover)
	}
	if _, exists := discover["_meta"]; !exists {
		t.Fatalf("server/discover must keep serverInfo: %#v", discover)
	}
}

// A magnitude past int range converts to a large negative number. Every mode
// must reject it up front: delta_seconds in particular applies no range check
// of its own, so the converted value would survive as far as the position
// arithmetic and clamp into a seek back to the start of the media.
func TestToolsCallSeekBeamingRejectsOutOfRangeValue(t *testing.T) {
	for _, mode := range []string{"absolute_seconds", "percent", "from_end_seconds", "delta_seconds"} {
		t.Run(mode, func(t *testing.T) {
			input := bytes.NewBuffer(nil)
			output := bytes.NewBuffer(nil)

			writeRequest(t, input, map[string]any{
				"jsonrpc": "2.0",
				"id":      91,
				"method":  "tools/call",
				"params": map[string]any{
					"name": "seek_beaming",
					"arguments": map[string]any{
						"session_id": "sess_seek_1",
						"mode":       mode,
						"value":      1e20,
					},
				},
			})

			controller := &fakeBeamController{}
			srv := New(input, output, Config{BeamController: controller})
			if err := srv.Run(context.Background()); err != nil {
				t.Fatalf("run server: %v", err)
			}

			responses := readResponses(t, output.Bytes())
			if len(responses) != 1 {
				t.Fatalf("expected 1 response, got %d", len(responses))
			}
			errObj, isError := responses[0]["error"].(map[string]any)
			if !isError {
				t.Fatalf("expected an error response, got %#v", responses[0])
			}
			if errObj["code"].(float64) != -32602 {
				t.Fatalf("expected -32602, got %v", errObj["code"])
			}

			// The seek must be rejected before it can reach the device.
			controller.mu.Lock()
			defer controller.mu.Unlock()
			if controller.seekReq.SessionID != "" {
				t.Fatalf("controller must not be called: %#v", controller.seekReq)
			}
		})
	}
}

// The schema must advertise the same bound the handler enforces, so a model
// sees the limit rather than discovering it through a rejected call.
func TestSeekBeamingSchemaBoundsValue(t *testing.T) {
	for _, entry := range staticTools() {
		if entry.Name != "seek_beaming" {
			continue
		}
		properties := entry.InputSchema["properties"].(map[string]any)
		value := properties["value"].(map[string]any)
		if value["minimum"] != -maxSeekSeconds || value["maximum"] != maxSeekSeconds {
			t.Fatalf("value must be bounded by +/-maxSeekSeconds: %#v", value)
		}
		return
	}
	t.Fatal("seek_beaming tool not found")
}

func TestToolsCallPairAirPlay(t *testing.T) {
	input := bytes.NewBuffer(nil)
	output := bytes.NewBuffer(nil)
	controller := &fakeBeamController{
		pairResult: &domain.PairAirPlayResult{
			OK: true, DeviceID: "dev_ap", DeviceName: "Apple TV",
			Status: domain.PairStatusPaired, Message: "Paired with Apple TV.",
		},
	}
	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "pair_airplay",
			"arguments": map[string]any{"target_device": " Apple TV ", "pin": "1234\n"},
		},
	})
	// A blank PIN is a malformed call, not a request to start pairing.
	writeRequest(t, input, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "pair_airplay",
			"arguments": map[string]any{"target_device": "Apple TV", "pin": "  "},
		},
	})

	srv := New(input, output, Config{BeamController: controller})
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("run server: %v", err)
	}
	responses := readResponses(t, output.Bytes())
	if len(responses) != 2 {
		t.Fatalf("expected 2 responses, got %d", len(responses))
	}
	// Tool calls run concurrently, so responses may arrive in any order.
	byID := map[float64]map[string]any{}
	for _, resp := range responses {
		byID[resp["id"].(float64)] = resp
	}
	structured := byID[1]["result"].(map[string]any)["structuredContent"].(map[string]any)
	if structured["status"] != domain.PairStatusPaired {
		t.Fatalf("unexpected pair result: %v", structured)
	}
	if controller.pairReq.TargetDevice != "Apple TV" || controller.pairReq.PIN != "1234" {
		t.Fatalf("unexpected pair request: %+v", controller.pairReq)
	}
	if code := byID[2]["error"].(map[string]any)["code"].(float64); code != -32602 {
		t.Fatalf("expected invalid params for blank pin, got %v", byID[2])
	}
}

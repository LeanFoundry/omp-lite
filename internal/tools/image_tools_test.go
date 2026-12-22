package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"omp-lite/internal/config"
	"omp-lite/internal/imgtools"
)

const testPNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

func imageKeyFor(provider, key string) func(context.Context, string) (string, error) {
	return func(_ context.Context, got string) (string, error) {
		if got != provider {
			return "", errors.New("unexpected provider " + got)
		}
		return key, nil
	}
}

func pngBytes(t *testing.T) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(testPNGBase64)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func decodeImageOutput(t *testing.T, result string) imageOutput {
	t.Helper()
	var out imageOutput
	if err := json.Unmarshal([]byte(result), &out); err != nil {
		t.Fatalf("invalid tool output %q: %v", result, err)
	}
	return out
}

// Each images.<name> block becomes one tool with that name.
func TestRegisterImagesRegistersOneToolPerGateway(t *testing.T) {
	cfg := imageConfig(map[string]config.ImageBackendConfig{"acme": {Model: "image/a"}, "initech": {Model: "image/b"}})
	r := NewRegistry()
	if err := RegisterImages(r, ImageDeps{Config: cfg}); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range r.Tools() {
		names = append(names, tool.Name)
		if tool.Approval != "write" || strings.TrimSpace(tool.Schema) == "" {
			t.Errorf("%s: approval %q, schema %q", tool.Name, tool.Approval, tool.Schema)
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"acme_generate_image", "initech_generate_image"}) {
		t.Fatalf("tools = %v", names)
	}
	if err := RegisterImages(r, ImageDeps{Config: cfg}); err == nil {
		t.Fatal("duplicate registration succeeded")
	}
	if err := RegisterImages(nil, ImageDeps{Config: cfg}); err == nil {
		t.Fatal("nil registry accepted")
	}
}

func TestImageToolDefaultsAndSave(t *testing.T) {
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer acme-key" {
			t.Errorf("auth = %q", r.Header.Get("Authorization"))
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		io.WriteString(w, `{"data":[{"b64_json":"`+testPNGBase64+`"}],"usage":{"total_tokens":3}}`)
	}))
	defer server.Close()

	cwd := t.TempDir()
	handler := testImageTool(&imgtools.Client{
		KeyFor:  imageKeyFor("acme", "acme-key"),
		HTTP:    server.Client(),
		BaseURL: server.URL,
		Timeout: 5 * time.Second,
	})
	result, err := handler.Execute(context.Background(), rawArgs(t, map[string]any{"prompt": "a dot"}), &Context{Cwd: cwd, SessionID: "sess-1"})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatal(result.Content)
	}
	if body["model"] != "image/test" || body["prompt"] != "a dot" {
		t.Errorf("body = %#v", body)
	}
	if _, present := body["size"]; present {
		t.Errorf("omitted size was sent: %#v", body)
	}
	out := decodeImageOutput(t, result.Content)
	if out.Provider != "acme" || out.Model != "image/test" || out.Operation != "generation" || out.SaveMode != "project" {
		t.Errorf("output = %+v", out)
	}
	if len(out.Images) != 1 {
		t.Fatalf("images = %d", len(out.Images))
	}
	img := out.Images[0]
	wantDir := filepath.Join(cwd, ".omp", "generated-images", "sess-1")
	if filepath.Dir(img.SavedPath) != wantDir {
		t.Errorf("saved under %s, want %s", filepath.Dir(img.SavedPath), wantDir)
	}
	if img.Width != 1 || img.Height != 1 || img.Format != "png" || img.ByteCount == 0 {
		t.Errorf("image = %+v", img)
	}
	saved, err := os.ReadFile(img.SavedPath)
	if err != nil || string(saved) != string(pngBytes(t)) {
		t.Fatalf("saved bytes = %d %v", len(saved), err)
	}
	if !strings.Contains(string(out.Usage), "total_tokens") {
		t.Errorf("usage = %s", out.Usage)
	}
}

func TestImageToolSizeModelAndCustomSave(t *testing.T) {
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		io.WriteString(w, `{"data":[{"b64_json":"`+testPNGBase64+`"}]}`)
	}))
	defer server.Close()

	cwd := t.TempDir()
	outside := t.TempDir()
	handler := testImageTool(&imgtools.Client{
		KeyFor: imageKeyFor("acme", "k"), HTTP: server.Client(), BaseURL: server.URL, Timeout: 5 * time.Second,
	})
	result, err := handler.Execute(context.Background(), rawArgs(t, map[string]any{
		"prompt": "x", "size": "1536x1024", "model": "image/other", "save": "custom", "saveDir": outside,
	}), &Context{Cwd: cwd})
	if err != nil || result.IsError {
		t.Fatalf("result = %+v err = %v", result, err)
	}
	if body["size"] != "1536x1024" || body["model"] != "image/other" {
		t.Errorf("body = %#v", body)
	}
	out := decodeImageOutput(t, result.Content)
	if out.SaveMode != "custom" || filepath.Dir(out.Images[0].SavedPath) != outside {
		t.Errorf("output = %+v", out)
	}
}

func TestImageToolRejectsBadSaveDirBeforeRequest(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"data":[{"b64_json":"`+testPNGBase64+`"}]}`)
	}))
	defer server.Close()
	handler := testImageTool(&imgtools.Client{
		KeyFor: imageKeyFor("acme", "k"), HTTP: server.Client(), BaseURL: server.URL, Timeout: 5 * time.Second,
	})
	for _, args := range []map[string]any{
		{"prompt": "x", "save": "custom"},
		{"prompt": "x", "save": "custom", "saveDir": "../escape"},
		{"prompt": "x", "save": "bogus"},
		{"prompt": "  "},
	} {
		result, err := handler.Execute(context.Background(), rawArgs(t, args), &Context{Cwd: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		if !result.IsError {
			t.Errorf("args %v accepted: %s", args, result.Content)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("billed requests = %d", calls.Load())
	}
}

func TestImageToolEditMultipart(t *testing.T) {
	input := pngBytes(t)
	var fields map[string]string
	var fileBytes []byte
	var fileType, fileName string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/edits" {
			t.Errorf("path = %s", r.URL.Path)
		}
		reader, err := r.MultipartReader()
		if err != nil {
			t.Errorf("multipart: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fields = map[string]string{}
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Errorf("part: %v", err)
				return
			}
			data, _ := io.ReadAll(part)
			if part.FormName() == "image" {
				fileBytes, fileType, fileName = data, part.Header.Get("Content-Type"), part.FileName()
				continue
			}
			fields[part.FormName()] = string(data)
		}
		io.WriteString(w, `{"data":[{"b64_json":"`+testPNGBase64+`","revised_prompt":"a pixel"}]}`)
	}))
	defer server.Close()

	dir := t.TempDir()
	inputPath := filepath.Join(dir, "input.png")
	if err := os.WriteFile(inputPath, input, 0o600); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	handler := testImageTool(&imgtools.Client{
		KeyFor: imageKeyFor("acme", "mh-key"), HTTP: server.Client(), BaseURL: server.URL, Timeout: 5 * time.Second,
	})
	steps, cfg, seed := 8, 2.5, int64(11)
	result, err := handler.Execute(context.Background(), rawArgs(t, map[string]any{
		"prompt": "make it red", "image": inputPath, "size": "1024x1024",
		"num_inference_steps": steps, "true_cfg_scale": cfg, "seed": seed,
	}), &Context{Cwd: cwd, SessionID: "sess"})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatal(result.Content)
	}
	if fields["model"] != "image/test" || fields["prompt"] != "make it red" || fields["size"] != "1024x1024" {
		t.Errorf("fields = %#v", fields)
	}
	if fields["num_inference_steps"] != "8" || fields["true_cfg_scale"] != "2.5" || fields["seed"] != "11" {
		t.Errorf("options = %#v", fields)
	}
	if fileType != "image/png" || fileName != "input.png" || string(fileBytes) != string(input) {
		t.Errorf("file = %q %q %d bytes", fileName, fileType, len(fileBytes))
	}
	out := decodeImageOutput(t, result.Content)
	if out.Operation != "edit" || out.Model != "image/test" {
		t.Errorf("output = %+v", out)
	}
	if out.Images[0].RevisedPrompt != "a pixel" {
		t.Errorf("image = %+v", out.Images[0])
	}
}

func TestImageToolRejectsInvalidOptions(t *testing.T) {
	handler := testImageTool(&imgtools.Client{})
	dir := t.TempDir()
	inputPath := filepath.Join(dir, "in.png")
	os.WriteFile(inputPath, pngBytes(t), 0o600)
	for _, args := range []map[string]any{
		{"prompt": "x", "size": "large"},
		{"prompt": "x", "size": "0x100"},
		{"prompt": "x", "num_inference_steps": 0},
		{"prompt": "x", "true_cfg_scale": -1},
		{"prompt": "x", "seed": -2},
		{"prompt": "x", "image": filepath.Join(dir, "missing.png")},
	} {
		result, err := handler.Execute(context.Background(), rawArgs(t, args), &Context{Cwd: dir})
		if err != nil {
			t.Fatal(err)
		}
		if !result.IsError {
			t.Errorf("args %v accepted", args)
		}
	}
}

func TestImageToolSaveNoneKeepsBytesOut(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"data":[{"b64_json":"`+testPNGBase64+`"}]}`)
	}))
	defer server.Close()
	cwd := t.TempDir()
	handler := testImageTool(&imgtools.Client{
		KeyFor: imageKeyFor("acme", "k"), HTTP: server.Client(), BaseURL: server.URL, Timeout: 5 * time.Second,
	})
	result, err := handler.Execute(context.Background(), rawArgs(t, map[string]any{"prompt": "x", "save": "none"}), &Context{Cwd: cwd})
	if err != nil || result.IsError {
		t.Fatalf("result = %+v err = %v", result, err)
	}
	if strings.Contains(result.Content, testPNGBase64) {
		t.Fatal("base64 leaked into the transcript")
	}
	if _, err := os.Stat(filepath.Join(cwd, ".omp")); !os.IsNotExist(err) {
		t.Fatalf("save=none created files: %v", err)
	}
	out := decodeImageOutput(t, result.Content)
	if out.SaveMode != "none" || out.Images[0].SavedPath != "" {
		t.Errorf("output = %+v", out)
	}
	if !strings.Contains(out.Note, "not written") {
		t.Errorf("note = %q", out.Note)
	}
}

func TestImageToolMissingCredentialIsRedacted(t *testing.T) {
	handler := testImageTool(&imgtools.Client{
		KeyFor: func(context.Context, string) (string, error) {
			return "", errors.New("no acme credential; tried Bearer sk-secret-token-999")
		},
	})
	result, err := handler.Execute(context.Background(), rawArgs(t, map[string]any{"prompt": "x"}), &Context{Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError || !strings.Contains(result.Content, "credentials unavailable") {
		t.Fatalf("result = %+v", result)
	}
	if strings.Contains(result.Content, "sk-secret-token-999") {
		t.Fatalf("credential leaked: %s", result.Content)
	}
}

func TestImageToolTimeoutClassification(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(150 * time.Millisecond)
		io.WriteString(w, `{"data":[{"b64_json":"`+testPNGBase64+`"}]}`)
	}))
	defer server.Close()
	handler := testImageTool(&imgtools.Client{
		KeyFor: imageKeyFor("acme", "k"), HTTP: server.Client(), BaseURL: server.URL, Timeout: 30 * time.Millisecond,
	})
	result, err := handler.Execute(context.Background(), rawArgs(t, map[string]any{"prompt": "x"}), &Context{Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError || !strings.Contains(result.Content, "timed out after") {
		t.Fatalf("result = %+v", result)
	}
}

func TestImageToolSchemasRejectInvalidArgsInRegistry(t *testing.T) {
	r := NewRegistry()
	if err := RegisterImages(r, ImageDeps{Config: imageConfig(map[string]config.ImageBackendConfig{"acme": {Model: "image/test"}}), KeyFor: imageKeyFor("acme", "k")}); err != nil {
		t.Fatal(err)
	}
	const name = "acme_generate_image"
	for _, args := range []map[string]any{
		{"prompt": "x", "steps": 4},
		{"prompt": "x", "image": 7},
	} {
		result := callTool(t, r, name, args, testContext(t))
		if !result.IsError || !strings.Contains(result.Content, "invalid arguments") {
			t.Errorf("%s accepted %v: %+v", name, args, result)
		}
	}
}

func rawArgs(t *testing.T, value map[string]any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func testImageTool(client *imgtools.Client) *imageTool {
	return newImageTool(client, "acme", config.ImageBackendConfig{Model: "image/test", CredentialProvider: "acme"})
}

func imageConfig(backends map[string]config.ImageBackendConfig) *config.Config {
	return &config.Config{Images: config.ImagesConfig{Backends: backends}}
}

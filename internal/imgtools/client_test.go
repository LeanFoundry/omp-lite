package imgtools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testProvider = "acme"
	testModel    = "image/test"
)

const png1x1Base64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

func testKeyFor(provider, key string) func(context.Context, string) (string, error) {
	return func(_ context.Context, got string) (string, error) {
		if got != provider {
			return "", errors.New("unexpected provider " + got)
		}
		return key, nil
	}
}

func base64Envelope() string {
	return `{"created":1,"data":[{"b64_json":"` + png1x1Base64 + `"}],"usage":{"total_tokens":12}}`
}

func TestCallGenerationJSON(t *testing.T) {
	var got struct {
		Method, Path, Auth, ContentType, Accept string
		Body                                    map[string]any
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Method = r.Method
		got.Path = r.URL.Path
		got.Auth = r.Header.Get("Authorization")
		got.ContentType = r.Header.Get("Content-Type")
		got.Accept = r.Header.Get("Accept")
		_ = json.NewDecoder(r.Body).Decode(&got.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, base64Envelope())
	}))
	defer server.Close()

	client := &Client{KeyFor: testKeyFor(testProvider, "acme-secret-key"), HTTP: server.Client(), BaseURL: server.URL}
	result, err := client.Call(context.Background(), Params{
		Provider: testProvider, Model: testModel, Prompt: "  a red dot  ", Size: "1024x1024",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Method != http.MethodPost || got.Path != "/images/generations" {
		t.Fatalf("request = %s %s", got.Method, got.Path)
	}
	if got.Auth != "Bearer acme-secret-key" {
		t.Errorf("Authorization = %q", got.Auth)
	}
	if !strings.HasPrefix(got.ContentType, "application/json") || got.Accept != "application/json" {
		t.Errorf("headers = %q %q", got.ContentType, got.Accept)
	}
	if got.Body["model"] != testModel || got.Body["prompt"] != "a red dot" || got.Body["size"] != "1024x1024" {
		t.Errorf("body = %#v", got.Body)
	}
	if result.Provider != testProvider || result.Model != testModel || result.Operation != "generation" {
		t.Errorf("result = %+v", result)
	}
	if len(result.Images) != 1 {
		t.Fatalf("images = %d", len(result.Images))
	}
	img := result.Images[0]
	if img.Format != "png" || img.Width != 1 || img.Height != 1 {
		t.Errorf("image = %+v", img)
	}
	if !strings.Contains(string(result.Usage), "total_tokens") {
		t.Errorf("usage = %s", result.Usage)
	}
}

func TestCallModelOverrideAndGeneration(t *testing.T) {
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		io.WriteString(w, base64Envelope())
	}))
	defer server.Close()

	client := &Client{KeyFor: testKeyFor(testProvider, "mh"), HTTP: server.Client(), BaseURL: server.URL}
	steps, cfg, seed := 8, 4.5, int64(7)
	if _, err := client.Call(context.Background(), Params{
		Provider: testProvider, Model: testModel, Prompt: "cat", Size: "512x768",
		NumInferenceSteps: &steps, TrueCFGScale: &cfg, Seed: &seed,
	}); err != nil {
		t.Fatal(err)
	}
	if body["model"] != testModel || body["size"] != "512x768" {
		t.Errorf("body = %#v", body)
	}
	if body["num_inference_steps"] != float64(8) || body["true_cfg_scale"] != 4.5 || body["seed"] != float64(7) {
		t.Errorf("options = %#v", body)
	}
}

func TestCallDownloadURLStripsCredential(t *testing.T) {
	var downloadAuth atomic.Value
	imageServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloadAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "image/png")
		w.Write(mustBase64(t, png1x1Base64))
	}))
	defer imageServer.Close()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"data":[{"url":"`+imageServer.URL+`/image.png"}]}`)
	}))
	defer apiServer.Close()

	client := &Client{KeyFor: testKeyFor(testProvider, "url-secret"), HTTP: imageServer.Client(), BaseURL: apiServer.URL}
	result, err := client.Call(context.Background(), Params{Provider: testProvider, Model: testModel, Prompt: "cat"})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := downloadAuth.Load().(string); got != "" {
		t.Errorf("download forwarded Authorization %q", got)
	}
	if len(result.Images) != 1 || result.Images[0].Format != "png" {
		t.Fatalf("result = %+v", result)
	}
}

func TestCallDownloadRejectsNonHTTPS(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"data":[{"url":"http://example.test/image.png"}]}`)
	}))
	defer server.Close()
	client := &Client{KeyFor: testKeyFor(testProvider, "k"), HTTP: server.Client(), BaseURL: server.URL}
	_, err := client.Call(context.Background(), Params{Provider: testProvider, Model: testModel, Prompt: "cat"})
	if err == nil || !strings.Contains(err.Error(), "HTTPS") {
		t.Fatalf("err = %v", err)
	}
}

func TestCallDownloadRedirectToHTTPRefused(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.test/image.png", http.StatusFound)
	}))
	defer server.Close()
	client := &Client{KeyFor: testKeyFor(testProvider, "k"), HTTP: server.Client(), BaseURL: server.URL}
	_, err := client.Call(context.Background(), Params{Provider: testProvider, Model: testModel, Prompt: "cat", Size: "16x16"})
	if err == nil || !strings.Contains(err.Error(), "non-HTTPS") {
		t.Fatalf("err = %v", err)
	}
}

func TestCallDownloadFollowsHTTPSRedirect(t *testing.T) {
	var downloadAuth atomic.Value
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/image.png":
			downloadAuth.Store(r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "image/png")
			w.Write(mustBase64(t, png1x1Base64))
		case "/signed":
			http.Redirect(w, r, "/image.png", http.StatusFound)
		default:
			io.WriteString(w, `{"data":[{"url":"`+serverURL(r)+`/signed"}]}`)
		}
	}))
	defer server.Close()
	client := &Client{KeyFor: testKeyFor(testProvider, "k"), HTTP: server.Client(), BaseURL: server.URL}
	result, err := client.Call(context.Background(), Params{Provider: testProvider, Model: testModel, Prompt: "cat"})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := downloadAuth.Load().(string); got != "" {
		t.Errorf("redirected download carried Authorization %q", got)
	}
	if len(result.Images) != 1 {
		t.Fatalf("result = %+v", result)
	}
}

func TestCallDownloadCap(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/image.png" {
			io.WriteString(w, `{"data":[{"url":"`+serverURL(r)+`/image.png"}]}`)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		chunk := make([]byte, 1<<20)
		for range 35 {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
		w.Write([]byte{0, 0, 0})
	}))
	defer server.Close()
	client := &Client{KeyFor: testKeyFor(testProvider, "k"), HTTP: server.Client(), BaseURL: server.URL}
	_, err := client.Call(context.Background(), Params{Provider: testProvider, Model: testModel, Prompt: "cat", Size: "16x16"})
	if err == nil || !strings.Contains(err.Error(), "exceeds 35 MiB") {
		t.Fatalf("err = %v", err)
	}
}

// serverURL reconstructs the TLS test server origin from the request host.
func serverURL(r *http.Request) string {
	return "https://" + r.Host
}

func TestCallHTTPErrorRedactsSecretsAndDoesNotRetry(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"bad key sk-live-123456789","authorization":"Bearer sk-live-123456789"}`)
	}))
	defer server.Close()
	client := &Client{KeyFor: testKeyFor(testProvider, "sk-live-123456789"), HTTP: server.Client(), BaseURL: server.URL}
	_, err := client.Call(context.Background(), Params{Provider: testProvider, Model: testModel, Prompt: "cat"})
	if err == nil {
		t.Fatal("expected an error")
	}
	message := err.Error()
	if strings.Contains(message, "sk-live-123456789") {
		t.Fatalf("credential leaked: %s", message)
	}
	if !strings.Contains(message, "[redacted]") || !strings.Contains(message, "HTTP 400") {
		t.Fatalf("message = %s", message)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d", calls.Load())
	}
}

func TestCallMissingCredential(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("request reached the server without a credential")
	}))
	defer server.Close()
	client := &Client{
		KeyFor: func(context.Context, string) (string, error) {
			return "", errors.New("provider acme: credential missing")
		},
		HTTP:    server.Client(),
		BaseURL: server.URL,
	}
	_, err := client.Call(context.Background(), Params{Provider: testProvider, Model: testModel, Prompt: "cat"})
	if err == nil || !strings.Contains(err.Error(), "credentials unavailable") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "Bearer") {
		t.Fatalf("err = %v", err)
	}
}

func TestCallInvalidEnvelopes(t *testing.T) {
	cases := map[string]string{
		"error field":     `{"error":{"message":"boom"}}`,
		"empty data":      `{"data":[]}`,
		"neither field":   `{"data":[{}]}`,
		"null base64":     `{"data":[{"b64_json":null}]}`,
		"data wrong type": `{"data":"nope"}`,
		"not json":        `<html>oops</html>`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				io.WriteString(w, body)
			}))
			defer server.Close()
			client := &Client{KeyFor: testKeyFor(testProvider, "k"), HTTP: server.Client(), BaseURL: server.URL}
			if _, err := client.Call(context.Background(), Params{Provider: testProvider, Model: testModel, Prompt: "cat"}); err == nil {
				t.Fatalf("expected an error for %s", body)
			}
		})
	}
}

func TestCallTimeoutClassification(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(150 * time.Millisecond)
		io.WriteString(w, base64Envelope())
	}))
	defer server.Close()
	client := &Client{KeyFor: testKeyFor(testProvider, "k"), HTTP: server.Client(), BaseURL: server.URL, Timeout: 40 * time.Millisecond}
	_, err := client.Call(context.Background(), Params{Provider: testProvider, Model: testModel, Prompt: "cat"})
	if err == nil || !strings.Contains(err.Error(), "timed out after") {
		t.Fatalf("err = %v", err)
	}
}

func TestCallMultipartEdit(t *testing.T) {
	var fields map[string]string
	var fileBytes []byte
	var fileName, fileType string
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
				fileBytes = data
				fileName = part.FileName()
				fileType = part.Header.Get("Content-Type")
				continue
			}
			fields[part.FormName()] = string(data)
		}
		io.WriteString(w, `{"data":[{"b64_json":"`+png1x1Base64+`","revised_prompt":"a red dot"}]}`)
	}))
	defer server.Close()

	input := mustBase64(t, png1x1Base64)
	steps, cfg, seed := 9, 3.5, int64(42)
	client := &Client{KeyFor: testKeyFor(testProvider, "k"), HTTP: server.Client(), BaseURL: server.URL}
	result, err := client.Call(context.Background(), Params{
		Provider: testProvider, Model: testModel, Prompt: "make it red", Size: "256x256",
		ImageData: input, ImageName: "/tmp/fixtures/input.png", ImageFormat: "png",
		NumInferenceSteps: &steps, TrueCFGScale: &cfg, Seed: &seed,
	})
	if err != nil {
		t.Fatal(err)
	}
	if fields["model"] != testModel || fields["prompt"] != "make it red" || fields["size"] != "256x256" {
		t.Errorf("fields = %#v", fields)
	}
	if fields["num_inference_steps"] != "9" || fields["true_cfg_scale"] != "3.5" || fields["seed"] != "42" {
		t.Errorf("options = %#v", fields)
	}
	if fileName != "input.png" || fileType != "image/png" {
		t.Errorf("file = %q %q", fileName, fileType)
	}
	if string(fileBytes) != string(input) {
		t.Errorf("file bytes differ (%d vs %d)", len(fileBytes), len(input))
	}
	if result.Operation != "edit" || result.Images[0].RevisedPrompt != "a red dot" {
		t.Errorf("result = %+v", result)
	}
}

func TestCallRejectsEmptyPromptAndUnknownProvider(t *testing.T) {
	client := &Client{}
	if _, err := client.Call(context.Background(), Params{Provider: testProvider, Model: testModel, Prompt: "   "}); err == nil {
		t.Fatal("empty prompt accepted")
	}
	if _, err := client.Call(context.Background(), Params{Provider: "bogus", Prompt: "x"}); err == nil {
		t.Fatal("unknown provider accepted")
	}
}

func mustBase64(t *testing.T, encoded string) []byte {
	t.Helper()
	data, err := decodeBase64Image(encoded)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestCallLargeErrorBodyKeepsConnectionReusable(t *testing.T) {
	var conns atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		io.WriteString(w, strings.Repeat("x", 1<<20))
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	server.Start()
	defer server.Close()
	client := &Client{KeyFor: testKeyFor(testProvider, "acme-secret-key"), HTTP: server.Client(), BaseURL: server.URL}
	for i := 0; i < 2; i++ {
		_, err := client.Call(context.Background(), Params{Provider: testProvider, Model: testModel, Prompt: "cat"})
		if err == nil || !strings.Contains(err.Error(), "HTTP 502") {
			t.Fatalf("call %d err = %v", i, err)
		}
	}
	if conns.Load() != 1 {
		t.Fatalf("connections = %d, want 1 (body not drained)", conns.Load())
	}
}

func TestCallErrorEnvelopeReportsProviderMessage(t *testing.T) {
	cases := map[string]struct{ body, want string }{
		"object":   {`{"error":{"message":"quota exhausted for sk-live-123456789"}}`, "quota exhausted for [redacted]"},
		"string":   {`{"error":"model not found"}`, "model not found"},
		"no field": {`{"error":{"code":42},"data":[{"b64_json":"` + png1x1Base64 + `"}]}`, `{"code":42}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				io.WriteString(w, tc.body)
			}))
			defer server.Close()
			client := &Client{KeyFor: testKeyFor(testProvider, "sk-live-123456789"), HTTP: server.Client(), BaseURL: server.URL}
			_, err := client.Call(context.Background(), Params{Provider: testProvider, Model: testModel, Prompt: "cat"})
			if err == nil || !strings.Contains(err.Error(), "returned an error response: "+tc.want) {
				t.Fatalf("err = %v, want message %q", err, tc.want)
			}
		})
	}
}

// No gateway is built in: without an address no key leaves the machine.
func TestCallWithoutAGatewayAddressIsRefused(t *testing.T) {
	for _, provider := range []string{testProvider} {
		client := &Client{KeyFor: testKeyFor(provider, "k"), HTTP: &http.Client{Transport: refuse{t}}}
		if _, err := client.Call(context.Background(), Params{Provider: provider, Model: testModel, Prompt: "cat"}); err == nil || !strings.Contains(err.Error(), "images."+provider+".baseUrl") {
			t.Errorf("%s: err = %v", provider, err)
		}
	}
}

type refuse struct{ t *testing.T }

func (r refuse) RoundTrip(req *http.Request) (*http.Response, error) {
	r.t.Errorf("sent a request to %s", req.URL.Host)
	return nil, http.ErrUseLastResponse
}

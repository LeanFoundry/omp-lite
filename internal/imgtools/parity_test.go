package imgtools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestLimitsMatchParityFixture keeps the native constants in step
// with testdata/images/cases.json, the mock parity gate.
func TestLimitsMatchParityFixture(t *testing.T) {
	path := filepath.Join("..", "..", "testdata", "images", "cases.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		MaxInputBytes int64  `json:"maxInputBytes"`
		TimeoutMs     int64  `json:"timeoutMs"`
		PNGBase64     string `json:"png1x1Base64"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.MaxInputBytes != MaxImageBytes {
		t.Errorf("maxInputBytes = %d, native = %d", fixture.MaxInputBytes, MaxImageBytes)
	}
	if fixture.TimeoutMs != DefaultTimeout.Milliseconds() {
		t.Errorf("timeoutMs = %d, native = %d", fixture.TimeoutMs, DefaultTimeout.Milliseconds())
	}
	if fixture.PNGBase64 != png1x1Base64 {
		t.Error("fixture PNG differs from the test image")
	}
	if DefaultTimeout != 5*time.Minute {
		t.Errorf("default timeout = %s", DefaultTimeout)
	}
}

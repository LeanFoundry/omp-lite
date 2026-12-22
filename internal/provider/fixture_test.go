package provider

import "encoding/json"

// Case is one fixture case. Expect is kept as raw JSON so the structural
// comparison test does not depend on Go's field ordering.
type Case struct {
	ID               string          `json:"id"`
	Status           int             `json:"status"`
	ContentType      string          `json:"contentType"`
	Chunks           []string        `json:"chunks"`
	NetworkFailure   bool            `json:"networkFailure"`
	AbortAfterChunks int             `json:"abortAfterChunks"`
	Expect           json.RawMessage `json:"expect"`
}

// Fixture is one provider fixture file.
type Fixture struct {
	Provider string `json:"provider"`
	Cases    []Case `json:"cases"`
}

// LoadFixture decodes a fixture file from raw bytes.
func LoadFixture(data []byte) (*Fixture, error) {
	var fixture Fixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		return nil, err
	}
	return &fixture, nil
}

// ExpectedEvents decodes a case's expected event list for structural
// comparison. Numbers decode as float64, matching the actual-event decoder.
func (c Case) ExpectedEvents() ([]map[string]any, bool, error) {
	var expect struct {
		Events  []map[string]any `json:"events"`
		Aborted bool             `json:"aborted"`
	}
	if err := json.Unmarshal(c.Expect, &expect); err != nil {
		return nil, false, err
	}
	return expect.Events, expect.Aborted, nil
}

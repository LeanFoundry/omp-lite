package browser

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

func fetchVersion(ctx context.Context, client *http.Client, endpoint string) (*Version, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/json/version", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET /json/version: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /json/version: status %d", resp.StatusCode)
	}
	var version Version
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&version); err != nil {
		return nil, fmt.Errorf("GET /json/version: decode: %w", err)
	}
	return &version, nil
}

func fetchTargets(ctx context.Context, client *http.Client, endpoint string) ([]TargetInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/json/list", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET /json/list: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /json/list: status %d", resp.StatusCode)
	}
	reader := bufio.NewReader(io.LimitReader(resp.Body, 8<<20))
	var raw []struct {
		ID                   string `json:"id"`
		Type                 string `json:"type"`
		Title                string `json:"title"`
		URL                  string `json:"url"`
		Description          string `json:"description"`
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(reader).Decode(&raw); err != nil {
		return nil, fmt.Errorf("GET /json/list: decode: %w", err)
	}
	targets := make([]TargetInfo, 0, len(raw))
	for _, target := range raw {
		targets = append(targets, TargetInfo{
			ID: target.ID, Type: target.Type, Title: target.Title, URL: target.URL,
			Description: target.Description, WebSocketDebuggerURL: target.WebSocketDebuggerURL,
		})
	}
	return targets, nil
}

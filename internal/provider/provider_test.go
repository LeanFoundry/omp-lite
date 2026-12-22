package provider

import "testing"

func TestAPIEndpointVersionSegments(t *testing.T) {
	cases := []struct{ base, want string }{
		{"https://host", "https://host/v1/models"},
		{"https://host/", "https://host/v1/models"},
		{"https://host/proxy", "https://host/proxy/v1/models"},
		{"https://host/v1", "https://host/v1/models"},
		{"https://host/v2beta", "https://host/v2beta/models"},
		{"https://host/v1beta/openai", "https://host/v1beta/openai/models"},
		{"https://host/api/v4/", "https://host/api/v4/models"},
		{"https://v1.host", "https://v1.host/v1/models"},
	}
	for _, tc := range cases {
		if got := apiEndpoint(tc.base, "/models"); got != tc.want {
			t.Errorf("apiEndpoint(%q) = %q, want %q", tc.base, got, tc.want)
		}
	}
}

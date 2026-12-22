// Package settingsenv is the environment layer of the settings order that
// config and serving share: a key set in the store (the console) wins, then
// the environment, then the built-in default. Serving applies the layer and
// config shows it as the origin "env", so the console reports what runs.
//
// Only gateway.trusted_proxies has a variable. It depends on the network in
// front of serving and a first deployment needs it before anyone can log in;
// every other setting is set in the console or keeps its default.
package settingsenv

import "strings"

// TrustedProxies is the variable of gateway.trusted_proxies: a comma-separated
// list of addresses and CIDR ranges. A set but empty value trusts no peer.
const TrustedProxies = "SERVING_TRUSTED_PROXIES"

// Section returns the keys of a settings section (router, gateway, ...) that
// the environment sets, in the JSON shape of the store's rows: a list is a
// []any of strings. It returns nil when the environment sets none. lookup is
// os.LookupEnv or a test double.
func Section(name string, lookup func(string) (string, bool)) map[string]any {
	if name != "gateway" {
		return nil
	}
	s, ok := lookup(TrustedProxies)
	if !ok {
		return nil
	}
	list := []any{}
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			list = append(list, p)
		}
	}
	return map[string]any{"trusted_proxies": list}
}

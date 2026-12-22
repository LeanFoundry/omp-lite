package secrets

import (
	"fmt"
	"strings"
	"testing"
)

// Ported from omp's packages/coding-agent/test/secrets-detect.test.ts, minus
// the label/suggestedName fields and the unsafe-name check.
var (
	stripeKey   = strings.Join([]string{"sk", "test", "ABCDEFGHIJKLMNOPQRSTUVWXYZ1234"}, "_")
	highEntropy = "aB9$kL2mN8pQ4rT7vW1xZ3"
)

func kinds(spans []DetectedSpan) [][2]string {
	var out [][2]string
	for _, s := range spans {
		out = append(out, [2]string{s.Kind, s.Value})
	}
	return out
}

func TestDetectFindsExactSpansInPasteOrder(t *testing.T) {
	text := "🔒 postgres://u:supersecretpw@db\nexport API_TOKEN=\"my_real_secret_val\"; " + stripeKey
	got := detectPastedSecrets(text)
	want := []DetectedSpan{
		{Value: "supersecretpw", Kind: "url-password"},
		{Value: "my_real_secret_val", Kind: "env-assignment"},
		{Value: stripeKey, Kind: "pattern"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i, w := range want {
		start := strings.Index(text, w.Value)
		if got[i].Value != w.Value || got[i].Kind != w.Kind || got[i].Start != start || got[i].End != start+len(w.Value) {
			t.Errorf("span %d = %+v, want %+v at %d", i, got[i], w, start)
		}
	}
}

func TestDetectPrefersCredentialShapes(t *testing.T) {
	text := strings.Join([]string{
		"API_TOKEN='" + stripeKey + "'",
		"postgres://u:" + stripeKey + "@db",
		`DATABASE_PASSWORD="postgres://u:supersecretpw@db"`,
		"Bearer " + stripeKey,
	}, "\n")
	got := fmt.Sprint(kinds(detectPastedSecrets(text)))
	want := fmt.Sprint([][2]string{{"pattern", stripeKey}, {"pattern", stripeKey}, {"url-password", "supersecretpw"}, {"pattern", stripeKey}})
	if got != want {
		t.Fatalf("got %s\nwant %s", got, want)
	}
}

func TestDetectKeepsPEMTogether(t *testing.T) {
	pem := strings.Join([]string{"-----BEGIN PRIVATE KEY-----", "synthetic-pem-body", "-----END PRIVATE KEY-----"}, "\n")
	text := pem + "\nAPI_PASSWORD='quoted value with spaces'; AUTH_TOKEN=bare-secret-value"
	got := fmt.Sprint(kinds(detectPastedSecrets(text)))
	want := fmt.Sprint([][2]string{{"pattern", pem}, {"env-assignment", "quoted value with spaces"}, {"env-assignment", "bare-secret-value"}})
	if got != want {
		t.Fatalf("got %s\nwant %s", got, want)
	}
}

func TestDetectHighEntropyOnlyForStandaloneToken(t *testing.T) {
	got := detectPastedSecrets("  " + highEntropy + "\r\n")
	if len(got) != 1 || got[0].Kind != "high-entropy" || got[0].Value != highEntropy || got[0].Start != 2 || got[0].End != 2+len(highEntropy) {
		t.Fatalf("got %+v", got)
	}
	if got := detectPastedSecrets("unstructured text " + highEntropy); len(got) != 0 {
		t.Fatalf("embedded token detected: %+v", got)
	}
	for _, token := range []string{"Xk3pQ9aZ_m2Rt7Lw-8vNc4Hy", "Xk3-pQ9-aZ2-mRt-7Lw-vNc-4Hy", "mRt-vNc-kLw-pQz-aZb-xYc-qWe", "ABCD-1234-EFGH-5678-IJKL"} {
		if got := fmt.Sprint(kinds(detectPastedSecrets(token))); got != fmt.Sprint([][2]string{{"high-entropy", token}}) {
			t.Errorf("%s: got %s", token, got)
		}
	}
}

func TestDetectProtectsFilenameLikeSuffix(t *testing.T) {
	for _, value := range []string{highEntropy + ".com", "Xk3.pQ9.aZ2.mRt.7Lw.vNc.key"} {
		got := detectPastedSecrets(value)
		if len(got) != 1 || got[0].Kind != "high-entropy" || got[0].Value != value || got[0].Start != 0 || got[0].End != len(value) {
			t.Errorf("%s: got %+v", value, got)
		}
	}
}

func TestDetectIgnoresNonSecretInput(t *testing.T) {
	for _, text := range []string{
		"b171dfad5291605864ea5ab6d0fd85e226b0bc3b",
		"de305d54-75b4-431b-adb2-eb6b9e546014",
		"/usr/local/bin/file.ts",
		"relative8/path3/to/lib17/File33.ts",
		`C:\Users\a1B2c3D4e5F6g7H8\file.txt`,
		"https://example.com/foo/bar",
		"RandomA5b6C7d8E9f0@example.com",
		"camelCaseLongIdentifierName",
		"a-long-but-readable-kebab-identifier",
		"a_long_but_readable_snake_identifier",
		"PrayStation_POEM_6_DOME_v2.mp4",
		"PrayStation_POEM_6_DOME_v2",
		"getUserId_fromSessionToken",
		"XMLHttpRequest_polyfill_test",
		"fooBar_bazQux_isOkToRun",
		"Screenshot_2026-12-03_11-49-51.png",
		"report-Q4_FINAL_v3.docx",
		"PrayStation_POEM_6_DOME_1080p.mp4",
		"d41d8cd98f00b204e9800998ecf8427e.JPG",
		"@s:random-a1B2c3D4e5F6g7h8",
		"$$CREDENTIAL_UCJ4FX2TWKQ6490:AA$$",
		"API_KEY=changeme",
		"API_KEY=your_api_key",
		"API_KEY=replace_me",
		"API_KEY=aaaaaaaaaaaaaaaaaaaaaa",
		"API_KEY='🔒🔒🔒🔒🔒🔒🔒🔒'",
		"API_KEY=<your-api-key>",
		"API_KEY=$MY_SECRET_VALUE",
		"API_KEY=${MY_SECRET_VALUE}",
		"API_KEY=$$CREDENTIAL_UCJ4FX2TWKQ6490:AA$$",
		"0123456789abcdef0123456789abcdef",
		"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"Ab1Ab1Ab1Ab1Ab1Ab1Ab1Ab1",
		"user_profile_sha256_hash",
		"Namespace::Inner::Class7Name",
		`C:\Users\someone\Documents\Report2`,
		"@UserProfileSha256_Hash9",
		"Zażółć_gęślą_jaźń_ĆźŻ9_ok",
	} {
		if got := detectPastedSecrets(text); len(got) != 0 {
			t.Errorf("%q detected as %+v", text, got)
		}
	}
}

// The lite patterns are not part of paste detection.
func TestDetectIgnoresLitePatterns(t *testing.T) {
	for _, text := range []string{"api_key = 0123456789abcdef", "sk-live-SECRET"} {
		if got := detectPastedSecrets(text); len(got) != 0 {
			t.Errorf("%q detected as %+v", text, got)
		}
	}
}

func TestScanPromptRegistersAndReusesPlaceholders(t *testing.T) {
	o := newObfuscator(nil, func() string { return testKey })
	if got := o.Obfuscate("deploy with AKIAIOSFODNN7EXAMPLE"); got != "deploy with AKIAIOSFODNN7EXAMPLE" {
		t.Fatalf("auto must not scan before ScanPrompt: %q", got)
	}
	o.ScanPrompt("deploy with AKIAIOSFODNN7EXAMPLE")
	o.ScanPrompt("again AKIAIOSFODNN7EXAMPLE and ghp_" + strings.Repeat("a1", 18))
	got := o.Obfuscate("deploy with AKIAIOSFODNN7EXAMPLE")
	if got != "deploy with $$SECRET1_QXMYWOKLMXQN:U$$" {
		t.Fatalf("got %q", got)
	}
	second := o.Obfuscate("ghp_" + strings.Repeat("a1", 18))
	if !strings.HasPrefix(second, "$$SECRET2_") {
		t.Fatalf("second secret = %q", second)
	}
	if o.Restore(second) != "ghp_"+strings.Repeat("a1", 18) {
		t.Fatal("restore failed")
	}
	// The key itself is never registered as a secret to name.
	o.ScanPrompt(testKey + testKey)
	if got := o.Obfuscate("x " + testKey); strings.Contains(got, testKey) {
		t.Fatalf("key leaked: %q", got)
	}
	// A different key is left alone in auto.
	if got := o.Obfuscate("AKIAIOSFODNN7EXAMPLF"); got != "AKIAIOSFODNN7EXAMPLF" {
		t.Fatalf("unregistered value changed: %q", got)
	}
}

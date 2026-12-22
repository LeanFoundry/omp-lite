package secrets

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const testKey = "test-key-0123456789"

// scanner builds the on-mode scanner (built-in and lite patterns) with a fixed key.
func scanner(extra ...entry) *Obfuscator {
	entries := append([]entry(nil), extra...)
	for _, m := range builtinPatterns {
		entries = append(entries, entry{rx: m, friendly: m.name})
	}
	for _, m := range litePatterns {
		entries = append(entries, entry{rx: m, friendly: m.name})
	}
	o := newObfuscator(entries, func() string { return testKey })
	o.ensureKey()
	return o
}

func TestHashBaseMatchesOmp(t *testing.T) {
	// Computed with omp's buildHashBase algorithm in node (HMAC-SHA256, 64 bits, base 36).
	if got := hashBase(testKey, "AKIAIOSFODNN7EXAMPLE"); got != "QXMYWOKLMXQN" {
		t.Fatalf("hashBase = %s", got)
	}
	if got := hashBase(testKey, "AKIAIOSFODNN7EXAMPLE\x001"); got != "0VK7POXE3L86" {
		t.Fatalf("hashBase attempt 1 = %s", got)
	}
}

func TestPlaceholderShapeAndRoundTrip(t *testing.T) {
	o := scanner()
	out := o.Obfuscate("key is AKIAIOSFODNN7EXAMPLE ok")
	if out != "key is $$AWSACCESSKEY_QXMYWOKLMXQN:U$$ ok" {
		t.Fatalf("obfuscated = %q", out)
	}
	if got := o.Restore(out); got != "key is AKIAIOSFODNN7EXAMPLE ok" {
		t.Fatalf("restored = %q", got)
	}
	// A made-up friendly name restores through the bare form.
	if got := o.Restore("$$OTHER_QXMYWOKLMXQN:U$$"); got != "AKIAIOSFODNN7EXAMPLE" {
		t.Fatalf("bare restore = %q", got)
	}
	if got := o.Restore("$$QXMYWOKLMXQN:U$$"); got != "AKIAIOSFODNN7EXAMPLE" {
		t.Fatalf("unprefixed restore = %q", got)
	}
	if got := o.Restore("$$UNKNOWNUNKNOWN:U$$ and $$"); got != "$$UNKNOWNUNKNOWN:U$$ and $$" {
		t.Fatalf("unknown placeholder changed: %q", got)
	}
}

func TestSecondPassIsNoOp(t *testing.T) {
	o := scanner(entry{literal: "plain-secret-value"})
	text := "a AKIAIOSFODNN7EXAMPLE b plain-secret-value c Bearer abcdefghijklmnopqrstuvwxyz d"
	once := o.Obfuscate(text)
	if once == text {
		t.Fatal("nothing obfuscated")
	}
	if twice := o.Obfuscate(once); twice != once {
		t.Fatalf("second pass changed text:\n%q\n%q", once, twice)
	}
}

func TestBoundaries(t *testing.T) {
	o := scanner()
	for _, text := range []string{
		"xAKIAIOSFODNN7EXAMPLE",
		"AKIAIOSFODNN7EXAMPLEX",
		"-AKIAIOSFODNN7EXAMPLE",
		"AKIAIOSFODNN7EXAMPLE_",
		"task-description-xyz-long",
		"disk-usage-report",
	} {
		if got := o.Obfuscate(text); got != text {
			t.Errorf("%q was obfuscated to %q", text, got)
		}
	}
	// A failed left boundary retries from the next byte. The value the retry
	// finds is then known, so the earlier bare copy is replaced as well.
	if got := o.Obfuscate("xAKIAIOSFODNN7EXAMPLE AKIAIOSFODNN7EXAMPLE"); strings.Contains(got, "AKIAIOSFODNN7EXAMPLE") {
		t.Errorf("retry result = %q", got)
	}
}

func TestBearerBoundaries(t *testing.T) {
	o := scanner()
	token := "abcdefghijklmnopqrstuvwxyz0123"
	if got := o.Obfuscate("Authorization: Bearer " + token); strings.Contains(got, token) {
		t.Errorf("bearer token kept: %q", got)
	}
	if got := scanner().Obfuscate("xBearer " + token); !strings.Contains(got, token) {
		t.Errorf("a word byte before Bearer must block the match: %q", got)
	}
}

func TestShortValuesAreSkipped(t *testing.T) {
	o := scanner(entry{literal: "short"})
	if got := o.Obfuscate("a short value, token = abc"); got != "a short value, token = abc" {
		t.Fatalf("got %q", got)
	}
}

func TestReplaceMode(t *testing.T) {
	o := newObfuscator([]entry{
		{literal: "replace-me-please", replace: true, replacement: "REDACTED", hasReplacement: true},
		{literal: "default-marker-value", replace: true},
		{rx: &matcher{re: mustCompile(`pw-[0-9]{6}`)}, replace: true, replacement: "<pw>", hasReplacement: true},
	}, func() string { return testKey })
	o.ensureKey()
	got := o.Obfuscate("a replace-me-please b default-marker-value c pw-123456 d")
	marker := replacementMarker(testKey, "default-marker-value")
	if got != "a REDACTED b "+marker+" c <pw> d" {
		t.Fatalf("got %q", got)
	}
	if len(marker) != len("default-marker-value") || strings.Contains(marker, "default") {
		t.Fatalf("marker %q", marker)
	}
	if strings.Contains(o.Obfuscate("key "+testKey+" end"), testKey) {
		t.Fatal("the placeholder key itself was not replaced")
	}
	if got := o.Obfuscate(got); got != "a REDACTED b "+marker+" c <pw> d" {
		t.Fatalf("second pass: %q", got)
	}
}

func TestLiteralOrder(t *testing.T) {
	o := newObfuscator([]entry{{literal: "supersecret"}, {literal: "supersecret-and-more"}}, func() string { return testKey })
	got := o.Obfuscate("x supersecret-and-more y")
	if strings.Contains(got, "more") || strings.Count(got, "$$") != 2 {
		t.Fatalf("the longest literal must win: %q", got)
	}
}

func TestCollisionRetry(t *testing.T) {
	o := newObfuscator(nil, func() string { return testKey })
	o.ensureKey()
	first := hashBase(testKey, "value-one-12345")
	o.owner[first] = "someone else"
	ph := o.placeholder("value-one-12345", "")
	if strings.Contains(ph, first) || !strings.Contains(ph, hashBase(testKey, "value-one-12345\x001")) {
		t.Fatalf("placeholder %q should use attempt 1", ph)
	}
	if o.Restore(ph) != "value-one-12345" {
		t.Fatal("collision placeholder does not restore")
	}
}

func TestJSON(t *testing.T) {
	o := scanner()
	raw := `{"command":"curl -H 'k: AKIAIOSFODNN7EXAMPLE' <x>","n":12345678901234567890,"list":["AKIAIOSFODNN7EXAMPLE",1.50],"AKIAIOSFODNN7EXAMPLE":true}`
	out := o.ObfuscateJSON(raw)
	if strings.Contains(strings.ReplaceAll(out, `"AKIAIOSFODNN7EXAMPLE":true`, ""), "AKIAIOSFODNN7EXAMPLE") {
		t.Fatalf("value kept: %s", out)
	}
	if !strings.Contains(out, `"AKIAIOSFODNN7EXAMPLE":true`) || !strings.Contains(out, "12345678901234567890") || !strings.Contains(out, "1.50") || !strings.Contains(out, "<x>") {
		t.Fatalf("keys, numbers and html must survive: %s", out)
	}
	back := o.RestoreJSON(out)
	if !strings.Contains(back, `curl -H 'k: AKIAIOSFODNN7EXAMPLE' <x>`) {
		t.Fatalf("restore = %s", back)
	}
	clean := `{"a":"nothing to see","n":1}`
	if o.ObfuscateJSON(clean) != clean || o.RestoreJSON(clean) != clean {
		t.Fatal("unchanged JSON must come back byte for byte")
	}
	if got := o.ObfuscateJSON(`{"partial": "AKIAIOSFODNN7EXAMPLE`); strings.Contains(got, "AKIAIOSFODNN7EXAMPLE") {
		t.Fatalf("invalid JSON must still be scanned: %q", got)
	}
}

func TestNilObfuscatorIsIdentity(t *testing.T) {
	var o *Obfuscator
	if o.Obfuscate("AKIAIOSFODNN7EXAMPLE") != "AKIAIOSFODNN7EXAMPLE" || o.Restore("$$A$$") != "$$A$$" ||
		o.ObfuscateJSON("{}") != "{}" || o.RestoreJSON("{}") != "{}" {
		t.Fatal("nil obfuscator must be the identity")
	}
	o.ScanPrompt("AKIAIOSFODNN7EXAMPLE")
}

func TestConcurrentUse(t *testing.T) {
	o := scanner()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			value := fmt.Sprintf("AKIA%016d", i)
			for range 50 {
				if got := o.Restore(o.Obfuscate("v " + value)); got != "v "+value {
					t.Errorf("round trip = %q", got)
				}
			}
		}()
	}
	wg.Wait()
}

// motivating are the credential-shaped strings the request names: the fixtures
// of internal/memory/memory_test.go (TestSecretsRejectedAndRedacted) and
// internal/store/credentials_test.go. hide lists the substrings that must not survive.
var motivating = []struct{ text, hide string }{
	{"sk-abcdefghijklmnopqrstuvwxyz012345", "abcdefghijklmnopqrstuvwxyz012345"},
	{"AKIAIOSFODNN7EXAMPLE", "AKIAIOSFODNN7EXAMPLE"},
	{"-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n-----END RSA PRIVATE KEY-----", "MIIEowIBAAKCAQEA"},
	{"Authorization: Bearer abcdefghijklmnopqrstuvwxyz", "abcdefghijklmnopqrstuvwxyz"},
	{"api_key = 0123456789abcdef", "0123456789abcdef"},
	{"postgres://user:supersecret@db.example.com/app", "supersecret"},
	{"ghp_012345678901234567890123456789012345", "012345678901234567890123456789012345"},
	{"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.abcdefghijklmnop", "eyJzdWIiOiIxMjM0NTY3ODkwIn0"},
	{`{"key":"sk-live-SECRET","source":"login"}`, "sk-live-SECRET"},
	{`{"key":"sk-disabled"}`, "sk-disabled"},
	{`{"access":"sk-ant-oat-SECRET","refresh":"refresh-SECRET","expires":1}`, "sk-ant-oat-SECRET"},
	{`{"key":"sk-sealed-SECRET"}`, "sk-sealed-SECRET"},
}

// documentedMisses are plain JSON values no pattern can catch without
// matching ordinary words; the README and docs list them.
var documentedMisses = []string{
	`{"access":"sk-ant-oat-SECRET","refresh":"refresh-SECRET","expires":1}`,
	`{"access":"tok-expired-SECRET","refresh":"r","expires":1}`,
}

func TestMotivatingStringsAreObfuscated(t *testing.T) {
	o := scanner()
	for _, tc := range motivating {
		got := o.Obfuscate(tc.text)
		if strings.Contains(got, tc.hide) {
			t.Errorf("%q still holds %q: %q", tc.text, tc.hide, got)
		}
		if !strings.Contains(got, "$$") {
			t.Errorf("%q has no placeholder: %q", tc.text, got)
		}
		if back := o.Restore(got); back != tc.text {
			t.Errorf("restore(%q) = %q", got, back)
		}
	}
	for _, text := range documentedMisses[:1] {
		if got := o.Obfuscate(text); !strings.Contains(got, "refresh-SECRET") {
			t.Errorf("documented miss refresh-SECRET is now obfuscated (update the docs): %q", got)
		}
	}
	if got := o.Obfuscate(documentedMisses[1]); got != documentedMisses[1] {
		t.Errorf("documented miss tok-expired-SECRET is now obfuscated (update the docs): %q", got)
	}
}

func TestLiteKeyAssignmentAndURL(t *testing.T) {
	o := scanner()
	for text, hide := range map[string]string{
		`password: "hunter2hunter2"`:                  "hunter2hunter2",
		`export CLIENT_SECRET=abcd1234efgh`:           "abcd1234efgh",
		`{"api-key": "0123456789abcdef"}`:             "0123456789abcdef",
		`see https://bob:p%40ssw0rd!x@host.example/a`: "p%40ssw0rd!x",
	} {
		if got := o.Obfuscate(text); strings.Contains(got, hide) {
			t.Errorf("%q kept %q: %q", text, hide, got)
		}
	}
	for _, text := range []string{"token_expiry_seconds = 3600", "const tokenizer = new Tokenizer()", "password: short", "secrets = loadAll()"} {
		if got := o.Obfuscate(text); got != text {
			t.Errorf("%q was changed to %q", text, got)
		}
	}
}

func BenchmarkObfuscate5MB(b *testing.B) {
	o := scanner(entry{literal: "env-secret-value-1"}, entry{literal: "env-secret-value-2"})
	var history []string
	for i := 0; len(history) < 50; i++ {
		var sb strings.Builder
		for sb.Len() < 100<<10 {
			fmt.Fprintf(&sb, "func task%d() { disk-usage := compute(%d); log.Printf(\"risk-level %%d\", x) } // task-runner token_count\n", i, i)
		}
		history = append(history, sb.String())
	}
	b.SetBytes(5 << 20)
	b.ResetTimer()
	for range b.N {
		for _, text := range history {
			o.Obfuscate(text)
		}
	}
}

func mustCompile(expr string) *regexp.Regexp { return regexp.MustCompile(expr) }

// The gate-anchored scan must find what a whole-text scan of the same regex finds.
func TestGatedScanMatchesFullScan(t *testing.T) {
	stripe := "sk_test_" + strings.Repeat("ABCDEFGHIJ", 3)
	texts := []string{
		"xsk-" + strings.Repeat("a1", 30) + " sk-" + strings.Repeat("b2", 30) + " SK-" + strings.Repeat("C3", 30),
		"ghp_" + strings.Repeat("a", 36) + "*" + " ghp_" + strings.Repeat("a", 36) + " GHO_" + strings.Repeat("Z", 36),
		"AKIAIOSFODNN7EXAMPLE AKIAIOSFODNN7EXAMPLEX ASIAIOSFODNN7EXAMPLE xAKIAIOSFODNN7EXAMPLE",
		"Bearer " + strings.Repeat("x", 25) + " bearer " + strings.Repeat("y", 25) + "\nxBearer " + strings.Repeat("z", 25),
		stripe + " (" + stripe + ") " + stripe + "x",
		"-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY----- -----BEGIN EC PRIVATE KEY-----\nopen",
	}
	for _, m := range builtinPatterns {
		for _, text := range texts {
			var lc lowerCache
			got, want := m.spans(text, &lc), m.scanAll(text)
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("%s on %q: gated %v, full scan %v", m.name, text, got, want)
			}
		}
	}
}

func TestRegexValueIsReplacedEverywhere(t *testing.T) {
	const value = "abcdefgh12345678"
	// Same call: the bare value may come before or after the assignment.
	o := scanner()
	got := o.Obfuscate("using " + value + "\napi_key = " + value + "\nagain " + value)
	if strings.Contains(got, value) {
		t.Errorf("same call kept the value: %q", got)
	}
	// Later call: the value is known now.
	if later := o.Obfuscate("the key was " + value); strings.Contains(later, value) || !strings.Contains(later, "$$") {
		t.Errorf("later call kept the value: %q", later)
	}
	if back := o.Restore(got); !strings.Contains(back, "api_key = "+value) {
		t.Errorf("restore = %q", back)
	}
	// A bearer token and a URL password are learned the same way.
	token := "abcdefghijklmnopqrstuvwxyz0123"
	o = scanner()
	o.Obfuscate("Authorization: Bearer " + token)
	if later := o.Obfuscate("curl -H " + token); strings.Contains(later, token) {
		t.Errorf("bearer token kept: %q", later)
	}
}

func TestPlaceholderShapedTextIsScanned(t *testing.T) {
	o := scanner()
	for _, text := range []string{"$$AKIAIOSFODNN7EXAMPLE$$", "hunter$$AKIAIOSFODNN7EXAMPLE$$hunter"} {
		if got := o.Obfuscate(text); strings.Contains(got, "AKIAIOSFODNN7EXAMPLE") {
			t.Errorf("%q passed through as %q", text, got)
		}
	}
	o = scanner(entry{literal: "plain-secret-value"})
	for _, text := range []string{"x $$ABCD1234$$ y plain-secret-value", "$$FAKE_ABCD1234:U$$ plain-secret-value"} {
		if got := o.Obfuscate(text); strings.Contains(got, "plain-secret-value") {
			t.Errorf("%q kept the value: %q", text, got)
		}
	}
	minted := o.Obfuscate("plain-secret-value")
	if again := o.Obfuscate(minted); again != minted {
		t.Errorf("minted placeholder was rescanned: %q -> %q", minted, again)
	}
}

func TestConfiguredLiteralsAreMintedEagerly(t *testing.T) {
	entries := []entry{{literal: "env-secret-value-1"}, {literal: "named-secret-value", friendly: "NAMED"}}
	first := newObfuscator(entries, func() string { return testKey })
	first.ensureKey()
	ph := first.Obfuscate("a env-secret-value-1 b named-secret-value")
	// A second process with the same key and values has never seen the raw text.
	second := newObfuscator(entries, func() string { return testKey })
	second.ensureKey()
	if got := second.Restore(ph); got != "a env-secret-value-1 b named-secret-value" {
		t.Errorf("restore = %q (from %q)", got, ph)
	}
}

func TestReplaceModeHasNoMinimumLength(t *testing.T) {
	o := newObfuscator([]entry{
		{literal: "abc", replace: true, replacement: "XYZ", hasReplacement: true},
		{rx: &matcher{re: mustCompile(`pw\d`)}, replace: true, replacement: "***", hasReplacement: true},
		{literal: "other-obf"},
	}, func() string { return testKey })
	o.ensureKey()
	if got := o.Obfuscate("say abc and pw7 and other-obf!"); !strings.HasPrefix(got, "say XYZ and *** and $$") {
		t.Errorf("got %q", got)
	}
}

func TestKeyAssignmentHidesQuotedValueWithSpacesAndPunctuation(t *testing.T) {
	o := scanner()
	for text, hide := range map[string]string{
		`password: "correct horse battery"`: "correct horse battery",
		`password: "S3cr3t!pass"`:           "S3cr3t!pass",
		`{"token":'a.b:c%d$e-f'}`:           "a.b:c%d$e-f",
	} {
		if got := o.Obfuscate(text); strings.Contains(got, hide) {
			t.Errorf("%q kept %q: %q", text, hide, got)
		}
	}
}

func TestURLPasswordRunsToTheLastAt(t *testing.T) {
	o := scanner()
	got := o.Obfuscate("see https://bob:Xk3pL9vQ@2mR7@host.example/a")
	if strings.Contains(got, "Xk3pL9vQ") || strings.Contains(got, "2mR7") {
		t.Errorf("password with @ leaked: %q", got)
	}
}

func TestKeyAssignmentHidesValueWithDots(t *testing.T) {
	o := scanner()
	for text, hide := range map[string]string{
		"DB_PASSWORD=s3cr3t12.v4lue": "s3cr3t12",
		"token = abcdefgh12345678.x": "abcdefgh12345678",
	} {
		if got := o.Obfuscate(text); strings.Contains(got, hide) {
			t.Errorf("%q kept %q: %q", text, hide, got)
		}
	}
}

func TestLearnedWordsDoNotStripContext(t *testing.T) {
	const password = "Xk3pL9vQ2mR7"
	o := scanner()
	// The word is hidden where it matched, but is not remembered.
	o.Obfuscate("POSTGRES_PASSWORD: postgres")
	got := o.Obfuscate("DATABASE_URL=postgres://app:" + password + "@db:5432/app")
	if strings.Contains(got, password) || !strings.Contains(got, "postgres://") {
		t.Errorf("url password leaked or context destroyed: %q", got)
	}
	o = scanner()
	o.Obfuscate("password: password")
	if got := o.Obfuscate("password=" + password + " ok"); strings.Contains(got, password) {
		t.Errorf("password leaked: %q", got)
	}
	o = scanner()
	o.Obfuscate("let token = undefined;")
	if got := o.Obfuscate("x is undefined here"); got != "x is undefined here" {
		t.Errorf("a dictionary word was remembered: %q", got)
	}
	// A credential-shaped value is remembered and replaced wherever it appears.
	o = scanner()
	o.Obfuscate("api_key = abcdefgh12345678")
	if got := o.Obfuscate("later abcdefgh12345678"); strings.Contains(got, "abcdefgh12345678") {
		t.Errorf("credential-shaped value forgotten: %q", got)
	}
}

func TestConcurrentLearningHidesBareCopies(t *testing.T) {
	o := scanner()
	const workers, rounds = 8, 200
	for round := range rounds {
		value := fmt.Sprintf("abcd%08d", round)
		var wg sync.WaitGroup
		leaked := make(chan string, workers)
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if got := o.Obfuscate("api_key = " + value + "\nbare " + value); strings.Contains(got, value) {
					leaked <- got
				}
			}()
		}
		wg.Wait()
		close(leaked)
		for got := range leaked {
			t.Fatalf("round %d leaked %q: %q", round, value, got)
		}
	}
}

func TestPrivateKeyWithoutEndIsLinear(t *testing.T) {
	line := "-----BEGIN RSA PRIVATE KEY-----\n"
	o := scanner()
	text := strings.Repeat(line, 1<<20/len(line))
	start := time.Now()
	if got := o.Obfuscate(text); got != text {
		t.Fatal("an unterminated key was changed")
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("1 MB of BEGIN lines took %v", d)
	}
	both := line + "abc\n-----END RSA PRIVATE KEY-----\n" + line + "tail"
	if got := o.Obfuscate(both); strings.Contains(got, "abc") || !strings.HasSuffix(got, line+"tail") {
		t.Errorf("got %q", got)
	}
}

func BenchmarkObfuscatePEMLines5MB(b *testing.B) {
	o := scanner()
	text := strings.Repeat("-----BEGIN RSA PRIVATE KEY-----\n", (5<<20)/32)
	b.SetBytes(int64(len(text)))
	b.ResetTimer()
	for range b.N {
		o.Obfuscate(text)
	}
}

func BenchmarkObfuscateProse5MB(b *testing.B) {
	o := scanner()
	var history []string
	for i := 0; len(history) < 50; i++ {
		var sb strings.Builder
		for sb.Len() < 100<<10 {
			fmt.Fprintf(&sb, "See https://example.com/docs/%d and http://host:8080/path?q=%d for the token budget, the secret sauce and the password policy (token = %d).\n", i, i, i)
		}
		history = append(history, sb.String())
	}
	b.SetBytes(5 << 20)
	b.ResetTimer()
	for range b.N {
		for _, text := range history {
			o.Obfuscate(text)
		}
	}
}

// A configured value must not erase the context a pattern needs: every find is
// made on the same text and merged, whatever the order.
func TestConfiguredValueDoesNotStripPatternContext(t *testing.T) {
	const password = "Xk3pL9vQ2mR7"
	o := scanner(entry{literal: "postgres"})
	line := "DATABASE_URL=postgres://app:" + password + "@prod:5432/app"
	got := o.Obfuscate(line)
	if strings.Contains(got, password) || strings.Contains(got, "postgres") {
		t.Errorf("configured value or url password leaked: %q", got)
	}
	if back := o.Restore(got); back != line {
		t.Errorf("restore = %q", back)
	}

	o = scanner(entry{literal: "password"})
	const value = "Zq8xW3vB7nM2"
	if got := o.Obfuscate("password = " + value); strings.Contains(got, value) {
		t.Errorf("value leaked: %q", got)
	}
}

func TestSecretGluedToHiddenValueIsHidden(t *testing.T) {
	const key = "AKIAIOSFODNN7EXAMPLE"
	for _, text := range []string{"mysecretprefix" + key, key + "mysecretsuffix", "x mysecretprefix" + key + "mysecretsuffix y"} {
		o := scanner(entry{literal: "mysecretprefix"}, entry{literal: "mysecretsuffix"})
		got := o.Obfuscate(text)
		if strings.Contains(got, key) || strings.Contains(got, "mysecret") {
			t.Errorf("Obfuscate(%q) = %q", text, got)
		}
		if again := o.Obfuscate(got); again != got {
			t.Errorf("second pass changed %q to %q", got, again)
		}
		if back := o.Restore(got); back != text {
			t.Errorf("restore = %q, want %q", back, text)
		}
	}
	o := scanner()
	o.Obfuscate("api_key = abcdefgh12345678")
	if got := o.Obfuscate("abcdefgh12345678" + key); strings.Contains(got, key) {
		t.Errorf("key glued to a learned value leaked: %q", got)
	}
}

func TestOverlappingFindsMergeIntoOnePlaceholder(t *testing.T) {
	const literal = "Xk3pL9vQ2m.R7abc"
	o := scanner(entry{literal: literal, friendly: "CONFIGURED"})
	got := o.Obfuscate("api_key=" + literal + " end")
	if strings.Contains(got, "Xk3pL9vQ2m") || strings.Contains(got, "R7abc") {
		t.Errorf("part of the literal leaked: %q", got)
	}
	if !strings.HasPrefix(got, "api_key=$$CONFIGURED_") || !strings.HasSuffix(got, " end") {
		t.Errorf("got %q, want one CONFIGURED placeholder", got)
	}
	// Two overlapping finds that neither covers merge into their union: one
	// placeholder, not two that split the value.
	o = scanner(entry{literal: "12345678.tail-xyz"})
	text := "token=abcdefgh12345678.tail-xyz"
	got = o.Obfuscate(text)
	if strings.Contains(got, "abcdefgh") || strings.Contains(got, "tail-xyz") || strings.Count(got, "$$") != 2 {
		t.Errorf("want one placeholder over the union: %q", got)
	}
	if back := o.Restore(got); back != text {
		t.Errorf("restore = %q", back)
	}
}

func TestSecondPassIsANoOp(t *testing.T) {
	o := scanner(entry{literal: "postgres"}, entry{literal: "Xk3pL9vQ2m.R7abc", friendly: "CFG"})
	inputs := []string{
		"DATABASE_URL=postgres://app:Xk3pL9vQ2mR7@prod:5432/app",
		"api_key=Xk3pL9vQ2m.R7abc and bare Xk3pL9vQ2m.R7abc",
		"using abcdefgh12345678\napi_key = abcdefgh12345678",
		"POSTGRES_PASSWORD: postgres",
		"a AKIAIOSFODNN7EXAMPLE b Bearer abcdefghijklmnopqrstuvwxyz c",
		"$$AKIAIOSFODNN7EXAMPLE$$ x",
	}
	for _, tc := range motivating {
		inputs = append(inputs, tc.text)
	}
	for _, in := range inputs {
		once := o.Obfuscate(in)
		if twice := o.Obfuscate(once); twice != once {
			t.Errorf("second pass changed %q:\n%q\n%q", in, once, twice)
		}
	}
}

// Streamed output can end partway into a secret; the caller holds that part
// back until the rest arrives.
func TestPartialSecretLen(t *testing.T) {
	pem := "-----BEGIN KEY-----\nzzSECRETzzLINE2zzQQ\n-----END KEY-----"
	o := newObfuscator([]entry{{literal: "supersecret"}, {literal: pem}}, func() string { return testKey })
	for _, c := range []struct {
		text string
		want int
	}{
		{"value: super", len("super")},
		{"value: supersecret", 0}, // complete: Obfuscate replaces it
		{"value: x", 0},           // no secret starts with "x"
		{"key\n" + pem[:25], 25},  // a multi-line secret cut after its first line
		{"value: s", 1},           // one byte that starts a secret
		{"no match here", 0},
	} {
		if got := o.PartialSecretLen(c.text); got != c.want {
			t.Errorf("PartialSecretLen(%q) = %d, want %d", c.text, got, c.want)
		}
	}
	var nilObf *Obfuscator
	if nilObf.PartialSecretLen("super") != 0 {
		t.Error("a nil obfuscator holds nothing back")
	}
}

func TestReplaceModeAppliesToTextShorterThanMinimum(t *testing.T) {
	o := newObfuscator([]entry{
		{literal: "bob", replace: true, replacement: "USER", hasReplacement: true},
		{rx: &matcher{re: mustCompile(`pw\d`)}, replace: true, replacement: "***", hasReplacement: true},
	}, func() string { return testKey })
	o.ensureKey()
	for text, want := range map[string]string{"bob": "USER", "pw7": "***", "bob pw7": "USER ***", "hi": "hi"} {
		if got := o.Obfuscate(text); got != want {
			t.Errorf("Obfuscate(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestReplaceModeValueDoesNotHideSecretContext(t *testing.T) {
	o := scanner(entry{literal: "bobby", replace: true, replacement: "USER", hasReplacement: true})
	for text, leak := range map[string]string{
		"dsn postgres://bobby:Sup3rSecret99@db.local/app": "Sup3rSecret99",
		"API_TOKEN=abcbobbydefghij1234567":                "defghij1234567",
	} {
		got := o.Obfuscate(text)
		if strings.Contains(got, leak) {
			t.Errorf("Obfuscate(%q) leaked %q: %q", text, leak, got)
		}
		if strings.Contains(got, "bobby") {
			t.Errorf("Obfuscate(%q) kept the replace literal: %q", text, got)
		}
	}
}

// A value a pattern found is known only to the process that saw it: after a
// resume its placeholder cannot be turned back until the value is seen again.
func TestUnrestorableFindsOnlyMintedShapesItCannotRestore(t *testing.T) {
	d := newDirs(t)
	first, _, _ := Load(d.opts("on", "API_KEY=env-secret-value"))
	learned := first.Obfuscate("password: Xk3pL9vQ2mR7")
	env := first.Obfuscate("env-secret-value")
	ph := strings.TrimPrefix(learned, "password: ")
	if ph == learned || !strings.HasPrefix(ph, "$$") {
		t.Fatalf("obfuscated = %q", learned)
	}
	args := `{"files":[{"text":"password: ` + ph + `"}]}`
	if first.Unrestorable(args) {
		t.Fatal("the process that minted the placeholder can restore it")
	}

	resumed, _, _ := Load(d.opts("on", "API_KEY=env-secret-value"))
	if !resumed.Unrestorable(args) {
		t.Fatalf("Unrestorable(%q) = false after a resume", args)
	}
	for _, fine := range []string{
		`{"cmd":"echo ` + env + `"}`,
		`{"cmd":"echo $$ $$HOME$$ $$DATABASE_URL$$ $$ABCD$$ $$$$"}`,
		`{"cmd":"$$CONFIGURATION$$ $$abcdefghijkl$$ $$ABCDEFGHIJKL:X$$ $$ABCDEFGHIJKL $$A_B_ABCDEFGHIJKL$$"}`,
	} {
		if resumed.Unrestorable(fine) {
			t.Errorf("Unrestorable(%q) = true", fine)
		}
	}
	resumed.Obfuscate("password: Xk3pL9vQ2mR7")
	if resumed.Unrestorable(args) {
		t.Fatal("reading the value again must make the old placeholder restorable")
	}
	var none *Obfuscator
	if none.Unrestorable(args) {
		t.Fatal("a nil obfuscator blocks nothing")
	}
}

func TestKeyAssignmentCoversEnvNamesAndPunctuatedValues(t *testing.T) {
	for text, hide := range map[string]string{
		`aws_secret_access_key = wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY`: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		`SECRET_KEY=abcd1234efgh5678`:                                      "abcd1234efgh5678",
		`DB_PASS=abcd1234efgh`:                                             "abcd1234efgh",
		`DB_PASSWORD=p@ssw0rd!234`:                                         "p@ssw0rd!234",
		`password: Tr0ub4dor&3xyz`:                                         "Tr0ub4dor&3xyz",
		`password=Xk3p.L9v$Q2mR7#`:                                         "Xk3p.L9v$Q2mR7#",
	} {
		got := scanner().Obfuscate(text)
		if strings.Contains(got, hide) || !strings.Contains(got, "$$") {
			t.Errorf("%q kept %q: %q", text, hide, got)
		}
	}
	// The value ends before the next parameter and before closing punctuation.
	for text, keep := range map[string]string{
		`GET /cb?token=abcd1234efgh&user=bob`:     "&user=bob",
		`Password=abcd1234efgh;Server=db`:         ";Server=db",
		`connect(password=abcd1234efgh, retry=1)`: ", retry=1)",
		`login(token=abcd1234efgh)`:               ")",
	} {
		got := scanner().Obfuscate(text)
		if strings.Contains(got, "abcd1234efgh") || !strings.HasSuffix(got, "$$"+keep) {
			t.Errorf("%q became %q, want only the value hidden", text, got)
		}
	}
}

func TestKeyAssignmentLeavesCodeAlone(t *testing.T) {
	for _, text := range []string{
		`token = getToken()`,
		`password: string`,
		`password: boolean;`,
		`token := os.Getenv("TOKEN")`,
		`token:=getToken()`,
		`if token == expectedToken {`,
		`secret = process.env.SECRET_KEY`,
		`api_key = settings.API_KEY;`,
		`password = request.form["password"]`,
		`token = tokens[0].value`,
		`password: Vec<String>,`,
		`secret: std::string`,
		`token: Optional[str] = None`,
		`password: z.string().min(8),`,
		`secret = base64.b64encode(raw)`,
		`let token = &self.token;`,
		`token = *tokenPointer`,
		`DB_PASS=$DB_PASSWORD`,
		`SECRET_KEY=${SECRET_KEY}`,
		`token=$(cat /run/token)`,
		`password: <your-password>`,
		`token: https://auth.example/oauth/token`,
		`first_pass = tokenize(source)`,
		`SECRET_KEYS = loadSecretKeys()`,
	} {
		if got := scanner().Obfuscate(text); got != text {
			t.Errorf("%q was changed to %q", text, got)
		}
	}
}

// An unquoted password may hold what a call, an index or a generic type starts
// with; only its letters-and-digits head tells it from code.
func TestKeyAssignmentHidesPasswordsWithBrackets(t *testing.T) {
	for text, hide := range map[string]string{
		`password=Sup3rSecretValue(9x`: "Sup3rSecretValue",
		`password=Sup3rSecretValue[9x`: "Sup3rSecretValue",
		`DB_PASSWORD=Kf83jdLq(2mZ!x`:   "Kf83jdLq(2mZ!x",
		`password: Tr0ub4dor<Horse9`:   "Tr0ub4dor<Horse9",
	} {
		if got := scanner().Obfuscate(text); strings.Contains(got, hide) {
			t.Errorf("%q kept %q: %q", text, hide, got)
		}
	}
}

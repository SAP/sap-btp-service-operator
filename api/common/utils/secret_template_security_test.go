package utils

import (
	"strings"
	"testing"
)

func TestSecretTemplateCredentialFormatting(t *testing.T) {
	data := GetSecretDataForTemplate(map[string]interface{}{
		"password":  "a\"b\nc",
		"client-id": "client",
		"empty":     "",
		"nested":    map[string]interface{}{"token": "value"},
	}, map[string]string{"plan": "TRIAL"})
	source := "stringData:\n" +
		"  password: {{ .credentials.password | quote }}\n" +
		"  client: {{ index .credentials \"client-id\" | upper | lower | quote }}\n" +
		"  fallback: {{ .credentials.empty | default \"fallback\" | quote }}\n" +
		"  token: {{ .credentials.nested.token | b64enc | b64dec | quote }}\n" +
		"  plan: {{ .instance.plan | lower | quote }}\n" +
		"  trimmed: {{ \" value \" | trim | quote }}\n" +
		"  nested: {{ (index .credentials \"nested\").token | quote }}\n"
	secret, err := CreateSecretFromTemplate("", source, "missingkey=error", data)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"password": "a\"b\nc", "client": "client", "fallback": "fallback",
		"token": "value", "plan": "trial", "trimmed": "value", "nested": "value",
	} {
		if got := secret.StringData[key]; got != want {
			t.Errorf("%s: got %q, want %q", key, got, want)
		}
	}
}

func TestSecretTemplateSourceLimits(t *testing.T) {
	maxSourceBytes := 2 * int(templateOutputMaxBytes)
	if err := checkTemplateSource(strings.Repeat("x", maxSourceBytes)); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{
		strings.Repeat("x", maxSourceBytes+1),
		strings.Repeat("é", maxSourceBytes/2+1),
		"{{ " + strings.Repeat("(", templateValueMaxDepth+1) + "\"x\"" + strings.Repeat(")", templateValueMaxDepth+1) + " }}",
	} {
		if _, err := CreateSecretFromTemplate("", source, "missingkey=error", nil); err == nil || !strings.Contains(err.Error(), "source exceeds") {
			t.Fatalf("expected a source limit error, got %v", err)
		}
	}
}

func TestSecretTemplateFormattingLimits(t *testing.T) {
	for _, tc := range []struct{ name, source, value, wantError string }{
		{"intermediate expansion", "{{ .value | b64enc | b64enc | b64enc | b64enc }}", strings.Repeat("x", 400000), "size limit"},
		{"cumulative work without output", strings.Repeat("{{ .value | trim }}", templateMaxWorkBytes/400000+1), strings.Repeat(" ", 400000), "work limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := executeTemplate("", tc.source, "missingkey=error", map[string]interface{}{"value": tc.value})
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("got %v, want error containing %q", err, tc.wantError)
			}
		})
	}
	// Budgets must be fresh on each render.
	for i := 0; i < 2; i++ {
		if _, err := executeTemplate("", "{{ .value | trim }}", "missingkey=error", map[string]interface{}{"value": strings.Repeat(" ", 400000)}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSecretTemplateRejectsUnsafeInput(t *testing.T) {
	cycle := map[string]interface{}{}
	cycle["cycle"] = cycle
	for _, value := range []interface{}{
		strings.Repeat("x", int(templateOutputMaxBytes)),
		make([]interface{}, templateOutputMaxBytes/16),
		cycle,
	} {
		if _, err := executeTemplate("", "{{ .value }}", "missingkey=error", map[string]interface{}{"value": value}); err == nil {
			t.Fatal("unsafe input was accepted")
		}
	}
}

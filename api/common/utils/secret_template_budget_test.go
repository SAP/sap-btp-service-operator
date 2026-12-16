package utils

import (
	"bytes"
	"fmt"
	"math"
	"strings"
	"testing"
	"text/template"
	"time"
)

func TestLimitedTemplateCompatibility(t *testing.T) {
	data := GetSecretDataForTemplate(map[string]interface{}{
		"password": "a\"b\nc", "count": 3,
		"nested": map[string]interface{}{"token": "value"},
		"items":  []interface{}{"one", "two"},
	}, map[string]string{"plan": "TRIAL"})
	for _, source := range []string{
		`{{ .credentials.password | quote }} {{ .credentials.nested.token | b64enc | b64dec }} {{ .instance.plan | lower }}`,
		`{{ range $key, $value := .credentials }}{{ $key }}={{ $value }};{{ end }}`,
		`{{ .credentials.items | join "," }} {{ .credentials.count | until }}`,
		`{{ define "value" }}{{ . | upper }}{{ end }}{{ range until 3 }}{{ template "value" "x" }}{{ end }}`,
		`{{ range 3 }}{{ range untilStep 1 3 1 }}{{ . }}{{ end }}{{ end }}`,
		`{{ range 5 }}{{ if eq . 1 }}{{ continue }}{{ end }}{{ if eq . 3 }}{{ break }}{{ end }}{{ . }}{{ end }}`,
		`{{ range until 0 }}no{{ else }}empty{{ end }} {{ with .instance }}{{ .plan }}{{ end }}`,
		`{{ "xy" | repeat 3 }} {{ repeat -1 "x" }} {{ repeat 0 "x" }} {{ repeat 1000000000 "" }}`,
		`{{ seq }}|{{ seq 5 }}|{{ seq -5 }}|{{ seq 0 }}|{{ seq 0 1 2 3 }}|{{ until -5 }}`,
		`{{ printf "%*d" 3 1000000000 }} {{ printf "%[2]*.[1]*[3]f" 2 8 1.234 }} {{ printf "%% %v %s" 42 "x" }}`,
		`{{ print "x" 42 }} {{ println "a" "b" }} {{ html "<tag>" }} {{ js "'" }} {{ urlquery "a b" }}`,
		`{{ indent 2 "a\nb" }}|{{ nindent -1 "a" }}|{{ wrapWith 4 ";" "one two three" }}|{{ replace "a" "bb" "a a" }}`,
		`{{ split "," "a,b" }} {{ splitList "," "a,b" }} {{ splitn "," 2 "a,b,c" }}`,
		`{{ regexFindAll "[ab]" "a b c" -1 }} {{ mustRegexFindAll "." "xy" 1 }} {{ regexSplit "," "a,b" -1 }}`,
		`{{ mustRegexSplit "," "a,b" -1 }} {{ regexReplaceAll "a" "abc" "x" }} {{ mustRegexReplaceAllLiteral "a" "abc" "$1" }}`,
		`{{ fromJson "{\"a\":1}" | toJson }} {{ mustFromJson "[1,2]" | toPrettyJson }} {{ fromJson "invalid" }}`,
		`{{ $d := dict "a" 1 }}{{ $_ := set $d "b" 2 }}{{ $d | deepCopy | toJson }} {{ merge $d (dict "c" 3) | toJson }} {{ $d.c }}`,
		`{{ mustMerge (dict "a" 1) (dict "b" 2) | toJson }} {{ mergeOverwrite (dict "a" 1) (dict "a" 2) | toJson }}`,
		`{{ $src := dict "nested" (dict "x" "one") }}{{ $dst := merge (dict) $src }}{{ $_ := set $src.nested "x" "two" }}{{ $dst.nested.x }}`,
		`{{ (semver "1.2.3").Major }} {{ semverCompare ">=1.0.0" "1.2.3" }} {{ date "2006" (toDate "2006" "2024") }}`,
	} {
		t.Run(source, func(t *testing.T) {
			original, err := template.New("original").Funcs(filteredFuncMap()).Parse(source)
			if err != nil {
				t.Fatal(err)
			}
			var want bytes.Buffer
			if err := original.Option("missingkey=error").Execute(&want, data); err != nil {
				t.Fatal(err)
			}
			got, err := executeTemplate("limited", source, "missingkey=error", data)
			if err != nil || string(got) != want.String() {
				t.Fatalf("got %q, %v; want %q", got, err, want.String())
			}
		})
	}
	for start := -2; start <= 2; start++ {
		for stop := -2; stop <= 2; stop++ {
			for step := -2; step <= 2; step++ {
				source := fmt.Sprintf("{{ untilStep %d %d %d }}|{{ seq %d %d %d }}", start, stop, step, start, step, stop)
				original := template.Must(template.New("original").Funcs(filteredFuncMap()).Parse(source))
				var want bytes.Buffer
				if err := original.Execute(&want, nil); err != nil {
					t.Fatal(err)
				}
				got, err := executeTemplate("limited", source, "missingkey=error", nil)
				if err != nil || string(got) != want.String() {
					t.Fatalf("%s: got %q, %v; want %q", source, got, err, want.String())
				}
			}
		}
	}
}

func TestLimitedTemplateRejectsDenialOfService(t *testing.T) {
	for _, source := range []string{
		`{{ repeat 1000000000 "x" }}`,
		`{{ range until 2000000000 }}{{ end }}`,
		`{{ range untilStep 0 2000000000 1 }}{{ end }}`,
		`{{ seq 2000000000 }}`,
		`{{ range 2000000000 }}{{ end }}`,
		`{{ $xs := until 100 }}{{ range $xs }}{{ range $xs }}{{ end }}{{ end }}`,
		`{{ define "loop" }}{{ template "loop" . }}{{ end }}{{ template "loop" . }}`,
		`{{ range 10000 }}{{ $unused := repeat 1000000 "x" }}{{ end }}`,
		`{{ $x := "x" }}{{ range 40 }}{{ $x = print $x $x }}{{ end }}`,
		`{{ indent 1000000000 "x" }}`,
		`{{ nindent 1000000000 "x" }}`,
		`{{ randAlphaNum 1000000000 }}`,
		`{{ randAlpha 1000000000 }}`,
		`{{ randNumeric 1000000000 }}`,
		`{{ randAscii 1000000000 }}`,
		`{{ printf "%1000000000s" "x" }}`,
		`{{ printf "%[1]*s" 1000000000 "x" }}`,
		`{{ $x := repeat 2000 "x" }}{{ replace "x" $x $x }}`,
		`{{ $x := repeat 2000 "x" }}{{ regexReplaceAll "x" $x $x }}`,
		`{{ $x := repeat 2000 "x" }}{{ wrapWith 1 $x (repeat 2000 "a ") }}`,
		`{{ join (repeat 2000 "x") (until 2000) }}`,
		`{{ regexFindAll "." (repeat 10000 "x") -1 }}`,
		`{{ $d := dict }}{{ $_ := set $d "self" $d }}{{ deepCopy $d }}`,
	} {
		t.Run(source, func(t *testing.T) {
			secret, err := CreateSecretFromTemplate("attack", source, "missingkey=error", nil)
			if err == nil || secret != nil || !strings.Contains(err.Error(), "limit") {
				t.Fatalf("got %v, %v; want limit error", secret, err)
			}
		})
	}
	// A new render gets fresh budgets after either success or failure.
	for i := 0; i < 2; i++ {
		secret, err := CreateSecretFromTemplate("healthy", "stringData:\n  value: ok\n", "missingkey=error", nil)
		if err != nil || secret.StringData["value"] != "ok" {
			t.Fatalf("healthy binding failed: %v", err)
		}
	}
}

func TestTemplateBudgetBoundaries(t *testing.T) {
	budget := newTemplateBudget()
	budget.deadline = time.Now().Add(-time.Second)
	if _, err := budget.step(); err == nil {
		t.Fatal("expired budget accepted")
	}
	for _, bounds := range [][3]int{{math.MinInt, math.MaxInt, 1}, {math.MaxInt, math.MinInt, -1}} {
		if _, err := boundedTemplateRange(bounds[0], bounds[1], bounds[2]); err == nil {
			t.Fatal("oversized range accepted")
		}
	}
	for _, bounds := range [][3]int{{1, 4, math.MaxInt}, {-1, -4, math.MinInt}} {
		values, err := boundedTemplateRange(bounds[0], bounds[1], bounds[2])
		if err != nil || len(values) != 1 || values[0] != bounds[0] {
			t.Fatalf("overflowing final step: %v, %v", values, err)
		}
	}
	// Injected guards must not write bytes or change the existing output boundary.
	source := strings.Repeat("x", int(templateOutputMaxBytes)) + `{{if false}}ignored{{end}}`
	if output, err := executeTemplate("boundary", source, "missingkey=error", nil); err != nil || len(output) != int(templateOutputMaxBytes) {
		t.Fatalf("output boundary: %d, %v", len(output), err)
	}
	if err := checkTemplateSource(strings.Repeat("{{if true}}", templateMaxSteps+1)); err == nil {
		t.Fatal("unbounded parser input accepted")
	}
	if err := checkTemplateSource(`{{print ` + strings.Repeat("0 ", 65536) + `}}`); err == nil {
		t.Fatal("unbounded single action accepted")
	}
	if err := checkTemplateSource(`{{` + strings.Repeat("(", templateValueMaxDepth+1) + `1` + strings.Repeat(")", templateValueMaxDepth+1) + `}}`); err == nil {
		t.Fatal("unbounded expression nesting accepted")
	}
	for _, source := range []string{
		strings.Repeat("x ", 100000),
		`{{/* quotes " and {{ ignored */}}` + `{{print "quoted }} value"}}`,
		`{{print ` + fmt.Sprintf("%q", strings.Repeat("x ", 100000)) + `}}`,
	} {
		if err := checkTemplateSource(source); err != nil {
			t.Fatalf("literal text rejected: %v", err)
		}
	}
	items := map[string]interface{}{}
	for i := 0; i < 200; i++ {
		items[fmt.Sprint(i)] = "value"
	}
	_, err := executeTemplate("map work", `{{range 1000}}{{range $.items}}{{break}}{{end}}{{end}}`, "missingkey=error", map[string]interface{}{"items": items})
	if err == nil || !strings.Contains(err.Error(), "work limit") {
		t.Fatalf("map sorting escaped work budget: %v", err)
	}
}

func TestTemplatePrintfRejectsCollectionExpansionBeforeFormatting(t *testing.T) {
	values := make([]int, 64)
	entries := make(map[int]int, 32)
	for i := 0; i < 32; i++ {
		entries[i] = i
	}
	for _, tc := range []struct {
		name, format string
		args         []interface{}
	}{
		{"slice width", "%262144d", []interface{}{values}},
		{"array precision", "%.262144d", []interface{}{[64]int{}}},
		{"dynamic width", "%*d", []interface{}{262144, values}},
		{"negative width", "%*d", []interface{}{-262144, values}},
		{"indexed precision", "%.[2]*[1]d", []interface{}{values, 262144}},
		{"nested values", "%262144d", []interface{}{[]interface{}{values}}},
		{"map keys and values", "%262144d", []interface{}{entries}},
		{"struct fields", "%262144d", []interface{}{struct{ Values []int }{values}}},
		{"pointer", "%262144d", []interface{}{&values}},
		{"reused argument", "%65536[1]d %65536[1]d", []interface{}{values}},
		{"complex components", "%262144f", []interface{}{make([]complex128, 32)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			printf := newTemplateBudget().guard("printf", func(string, ...interface{}) string {
				called = true
				return ""
			}).(func(string, ...interface{}) (string, error))
			_, err := printf(tc.format, tc.args...)
			if called || err == nil || !strings.Contains(err.Error(), "allocation limit") {
				t.Fatalf("formatter called: %v, error: %v; want rejection before formatting", called, err)
			}
		})
	}
	_, err := executeTemplate("printf expansion", `{{ printf "%262144d" (until 64) }}`, "missingkey=error", nil)
	if err == nil || !strings.Contains(err.Error(), "allocation limit") {
		t.Fatalf("expected allocation limit, got %v", err)
	}
}

func TestTemplatePrintfCollectionCompatibility(t *testing.T) {
	for _, tc := range []struct {
		format string
		args   []interface{}
	}{
		{"%4d", []interface{}{[]int{1, 2, 3}}},
		{"%[2]*.[1]*[3]f", []interface{}{2, 8, []float64{1.234, 5.678}}},
		{"%4d", []interface{}{map[int][]int{1: {2, 3}}}},
		{"%262144d %v", []interface{}{1, make([]int, 64)}},
		{"%2s", []interface{}{strings.Repeat("x", 100000)}},
		{"%4[1]d %3[1]d %%", []interface{}{[]int{1, 2}}},
	} {
		printf := newTemplateBudget().guard("printf", fmt.Sprintf).(func(string, ...interface{}) (string, error))
		got, err := printf(tc.format, tc.args...)
		want := fmt.Sprintf(tc.format, tc.args...)
		if err != nil || got != want {
			t.Fatalf("%s: output matches: %v, error: %v", tc.format, got == want, err)
		}
	}
}

func TestTemplateMergePreservesSharedMaps(t *testing.T) {
	for _, name := range []string{"merge", "mustMerge", "mergeOverwrite", "mustMergeOverwrite"} {
		for i, source := range []string{
			`{{ $x := dict "value" "one" }}{{ $src := dict "a" $x "b" $x }}{{ $dst := %s (dict) $src }}{{ $_ := set $x "value" "two" }}{{ $dst.a.value }} {{ $dst.b.value }}`,
			`{{ $x := dict "value" "one" }}{{ $dst := %s (dict) (dict "a" $x) (dict "b" $x) }}{{ $_ := set $dst.a "value" "two" }}{{ $x.value }} {{ $dst.b.value }}`,
			`{{ $x := dict "value" "one" }}{{ $dst := %s (dict "a" $x) (dict "b" $x) }}{{ $_ := set $x "value" "two" }}{{ $dst.a.value }} {{ $dst.b.value }}`,
			`{{ $x := dict "value" "one" }}{{ $dst := %s (dict "a" $x "b" $x) (dict "c" $x) }}{{ $_ := set $dst.c "value" "two" }}{{ $dst.a.value }} {{ $dst.b.value }}`,
			`{{ $x := dict "value" "one" }}{{ $src := dict "a" $x "b" $x }}{{ $dst := %s $src $src }}{{ $_ := set $x "value" "two" }}{{ $dst.a.value }} {{ $dst.b.value }}`,
			`{{ $x := dict "value" "one" }}{{ $dst := %s (dict) (dict "a" (list $x) "b" $x) }}{{ $_ := set $x "value" "two" }}{{ (index $dst.a 0).value }} {{ $dst.b.value }}`,
			`{{ $x := dict "value" "one" }}{{ $dst := %s (dict "a" $x "b" $x) (dict "a" (dict "value" "two")) }}{{ $dst.a.value }} {{ $dst.b.value }}`,
		} {
			t.Run(fmt.Sprintf("%s/%d", name, i), func(t *testing.T) {
				source = fmt.Sprintf(source, name)
				original := template.Must(template.New("original").Funcs(filteredFuncMap()).Parse(source))
				var want bytes.Buffer
				if err := original.Execute(&want, nil); err != nil {
					t.Fatal(err)
				}
				got, err := executeTemplate("limited", source, "missingkey=error", nil)
				if err != nil || string(got) != want.String() {
					t.Fatalf("got %q, %v; want %q", got, err, want.String())
				}
			})
		}
	}
}

func TestTemplateMergeRejectsCycles(t *testing.T) {
	for _, name := range []string{"merge", "mustMerge", "mergeOverwrite", "mustMergeOverwrite"} {
		for i, source := range []string{
			`{{ $d := dict }}{{ $_ := %s $d (dict "self" $d) }}`,
			`{{ $d := dict }}{{ $_ := %s $d (dict "self" $d) (dict "self" $d) }}`,
			`{{ $x := dict }}{{ $d := dict "a" $x "b" $x }}{{ $s := dict }}{{ $_ := %s $d (dict "a" (dict "x" $s)) (dict "b" (dict "x" (dict "ref" $s))) }}`,
		} {
			t.Run(fmt.Sprintf("%s/%d", name, i), func(t *testing.T) {
				_, err := executeTemplate("cyclic merge", fmt.Sprintf(source, name), "missingkey=error", nil)
				if err == nil || !strings.Contains(err.Error(), "limit") {
					t.Fatalf("expected a limit error, got %v", err)
				}
			})
		}
	}
}

package config

import (
	"strings"
	"testing"
)

// A merge can leave a section in the file twice. The last one must not win in
// silence: the repositories of the other would be gone (SIN-162).
func TestParse_RefusesARepeatedDesiredStateSection(t *testing.T) {
	t.Setenv("SECTION", "repos")
	const repos = "repos:\n  a: { protocol: pypi }\n"
	cases := []struct {
		name, body string
		want       []string
	}{
		{"Repos", repos + "repos:\n  b: { protocol: pypi }\n", []string{"test.yaml:3: repos: is written twice"}},
		{"ReposEmptyTheSecondTime", repos + "repos:\n", []string{"test.yaml:3: repos: is written twice"}},
		{"ReposEmptyTheFirstTime", "repos:\n" + repos, []string{"test.yaml:2: repos: is written twice"}},
		{"ReposNamedByAVariable", repos + "${SECTION}:\n  b: { protocol: pypi }\n", []string{"test.yaml:3: repos: is written twice"}},
		{"Lifecycle", "lifecycle: { stages: [dev] }\nlifecycle: { stages: [prod] }\n", []string{"test.yaml:2: lifecycle: is written twice"}},
		{"Defaults", repos + "defaults:\n  hosted: { read: [a] }\ndefaults:\n  hosted: { read: [b] }\n", []string{"test.yaml:5: defaults: is written twice"}},
		{"EveryRepeatIsReported", repos + "lifecycle: { stages: [dev] }\n" + repos + "lifecycle: { stages: [dev] }\n",
			[]string{"test.yaml:4: repos: is written twice", "test.yaml:6: lifecycle: is written twice"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.body), "test.yaml")
			if err == nil {
				t.Fatal("the file was accepted")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not say %q", err, want)
				}
			}
		})
	}
}

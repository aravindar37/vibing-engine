package secondary

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWithReadPreference(t *testing.T) {
	for in, want := range map[string]string{
		"mongodb://10.0.19.11:27016/":                       "mongodb://10.0.19.11:27016/?readPreference=secondaryPreferred",
		"mongodb://10.0.19.11:27016":                        "mongodb://10.0.19.11:27016/?readPreference=secondaryPreferred",
		"mongodb://u:p@h:1/app_1?authSource=admin":          "mongodb://u:p@h:1/app_1?authSource=admin&readPreference=secondaryPreferred",
		"mongodb+srv://u:p@c.example.net/?retryWrites=true": "mongodb+srv://u:p@c.example.net/?retryWrites=true&readPreference=secondaryPreferred",
	} {
		got, err := WithReadPreference(in, "secondaryPreferred")
		if err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := WithReadPreference("mongodb://h/?readPreference=primary", "secondary"); err == nil {
		t.Error("a second readPreference must be refused")
	}
	if _, err := WithReadPreference("mongodb://h/", "primary"); err == nil {
		t.Error("primary is not a secondary read preference")
	}
}

func TestLoadAndCheck(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	_ = os.WriteFile(p, []byte(`{"app":{"blog-cms":"x"},"ops":{"crm":["pipeline_value"]}}`), 0o600)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Mode != DefaultMode {
		t.Errorf("mode %s", c.Mode)
	}
	if c.Check("a", "blog-cms", nil, ScopeURL) != nil || c.Check("a", "crm", nil, ScopeURL) == nil {
		t.Error("url scope")
	}
	if c.Check("a", "crm", []string{"get_contact", "pipeline_value"}, ScopeOps) != nil || c.Check("a", "blog-cms", nil, ScopeOps) == nil || c.Check("a", "crm", []string{"get_contact"}, ScopeOps) == nil {
		t.Error("ops scope")
	}
	if !c.OpOK("crm", "pipeline_value") || c.OpOK("crm", "get_contact") {
		t.Error("OpOK")
	}
	if c.Check("a", "crm", nil, "bogus") == nil || c.Check("a", "crm", nil, "") != nil {
		t.Error("scope values")
	}
	_ = os.WriteFile(p, []byte(`{"app":{"crm":"x"},"ops":{"crm":["a"]}}`), 0o600)
	if _, err := Load(p); err == nil {
		t.Error("a blueprint in both lists must be refused")
	}
}

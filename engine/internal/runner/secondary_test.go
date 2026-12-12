package runner

import (
	"strings"
	"testing"

	"simengine/internal/config"
	"simengine/internal/model"
)

func secCfg(t *testing.T) (*config.Config, *model.Model) {
	cfg, m := testModel(t)
	cfg.SecondaryReads = "../../../secondary-reads.json"
	return cfg, m
}

// Every blueprint and endpoint that the classification names exists, and every endpoint it moves is a read.
func TestClassificationMatchesDefinitions(t *testing.T) {
	cfg, m := secCfg(t)
	cl, err := cfg.Secondary()
	if err != nil || cl == nil {
		t.Fatal(err)
	}
	bp := map[string]*model.App{}
	for _, a := range m.Apps {
		bp[a.BP] = a
	}
	for id := range cl.App {
		if bp[id] == nil {
			t.Errorf("app class names the unknown blueprint %s", id)
		}
	}
	for id, apis := range cl.Ops {
		a := bp[id]
		if a == nil {
			t.Errorf("ops class names the unknown blueprint %s", id)
			continue
		}
		for _, x := range apis {
			api := a.ByID[x]
			if api == nil {
				t.Errorf("%s: unknown endpoint %s", id, x)
			} else if !api.Read {
				t.Errorf("%s.%s (%s) is not a read", id, x, api.Op)
			}
		}
	}
	// 22 blueprints of five variants each are whole apps
	n := 0
	for _, a := range m.Apps {
		if cl.AppOK(a.BP) {
			n++
		}
	}
	if n != 110 {
		t.Errorf("%d apps are classified as whole apps, want 110", n)
	}
}

func apiIDs(a *model.App) []string {
	var ids []string
	for _, api := range a.APIs {
		ids = append(ids, api.ID)
	}
	return ids
}

func TestValidateSecondary(t *testing.T) {
	cfg, m := secCfg(t)
	cl, _ := cfg.Secondary()
	var urlApp, opsApp, neverApp string
	for _, a := range m.Apps {
		switch {
		case urlApp == "" && cl.AppOK(a.BP):
			urlApp = a.ID
		case opsApp == "" && !cl.AppOK(a.BP) && cl.OpsFor(a.BP, apiIDs(a)):
			opsApp = a.ID
		case neverApp == "" && !cl.AppOK(a.BP) && !cl.OpsFor(a.BP, apiIDs(a)):
			neverApp = a.ID
		}
	}
	sc := config.DefaultScenario()
	if err := ValidateSecondary(cfg, m, sc); err != nil {
		t.Fatalf("no secondary reads: %v", err)
	}
	sc.Apps[urlApp] = config.AppOv{SecondaryReads: "url"}
	sc.Apps[opsApp] = config.AppOv{SecondaryReads: "ops"}
	if err := ValidateSecondary(cfg, m, sc); err != nil {
		t.Fatalf("valid: %v", err)
	}
	if mode, err := cfg.ReadMode(sc); err != nil || mode != "secondaryPreferred" {
		t.Fatalf("mode %q %v", mode, err)
	}
	// an app that is not a whole app cannot take the connection-string read preference
	sc.Apps[opsApp] = config.AppOv{SecondaryReads: "url"}
	if err := ValidateSecondary(cfg, m, sc); err == nil || !strings.Contains(err.Error(), opsApp) {
		t.Fatalf("an ops-only app in url scope must be refused: %v", err)
	}
	sc.Apps[opsApp] = config.AppOv{SecondaryReads: "bogus"}
	if err := ValidateSecondary(cfg, m, sc); err == nil {
		t.Fatal("a bad scope must be refused")
	}
	if neverApp != "" {
		sc.Apps[opsApp] = config.AppOv{}
		sc.Apps[neverApp] = config.AppOv{SecondaryReads: "ops"}
		if err := ValidateSecondary(cfg, m, sc); err == nil {
			t.Fatal("an app that must read from the primary was accepted")
		}
	}
	// a bad read preference, and no classification file
	sc.Apps = map[string]config.AppOv{urlApp: {SecondaryReads: "url"}}
	sc.ReadPreference = "primary"
	if err := ValidateSecondary(cfg, m, sc); err == nil {
		t.Fatal("primary is not a secondary read preference")
	}
	sc.ReadPreference = ""
	cfg2, _ := testModel(t)
	if err := ValidateSecondary(cfg2, m, sc); err == nil {
		t.Fatal("secondary_reads without a classification file must be refused")
	}
}

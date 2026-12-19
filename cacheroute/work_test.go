package cacheroute

import (
	"testing"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/tinfoilsh/confidential-model-router/config"
)

func TestOnlyAnEnforcedPoolPlacesByPromptWork(t *testing.T) {
	for _, tc := range []struct {
		mode, set string
		want      bool
	}{
		{"enforced", "observe", true},
		{"enforced", "", false},
		{"enforced", "off", false},
		{"enforced", "true", false},
		{"enforced", "enforce", false},
		{"shadow", "observe", false},
		{"off", "observe", false},
	} {
		if got := SettingsFrom(&config.CacheRouteConfig{Mode: tc.mode, PlaceByPromptWork: tc.set}).PlacesByWork; got != tc.want {
			t.Errorf("mode %s, place_by_prompt_work %q: places by work = %t, want %t", tc.mode, tc.set, got, tc.want)
		}
	}
	if SettingsFrom(nil).PlacesByWork {
		t.Error("a model without a cache route places by prompt work")
	}
}

func TestAnUnrecognizedPromptWorkSettingIsLoggedOnce(t *testing.T) {
	logger := log.StandardLogger()
	previous := logger.ReplaceHooks(make(log.LevelHooks))
	t.Cleanup(func() { logger.ReplaceHooks(previous) })
	hook := logtest.NewLocal(logger)
	model := "work-" + t.Name()
	t.Cleanup(func() { DropModel(model) })

	for _, tc := range []struct {
		set  string
		want int
	}{
		{"", 0},
		{"off", 0},
		{"observe", 0},
		{"observ", 1},
		{"observ", 0},
		{"true", 1},
	} {
		hook.Reset()
		SetMode(model, &config.CacheRouteConfig{Mode: "enforced", PlaceByPromptWork: tc.set})
		logged := 0
		for _, entry := range hook.AllEntries() {
			if entry.Level == log.ErrorLevel && entry.Data["place_by_prompt_work"] == tc.set {
				logged++
			}
		}
		if logged != tc.want {
			t.Errorf("place_by_prompt_work %q: logged %d times as unrecognized, want %d", tc.set, logged, tc.want)
		}
	}
}

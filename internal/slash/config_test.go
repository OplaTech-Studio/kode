package slash_test

import (
	"context"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/slash"
)

func TestConfigCommand(t *testing.T) {
	t.Parallel()
	newRouter := func(picker slash.SessionPicker) (*slash.Router, *string) {
		value := "auto"
		return slash.NewRouter(slash.Options{Picker: picker, Settings: []slash.Setting{
			{Key: "ui.other", Label: "Other", Value: func() string { return "x" }, Choices: []slash.SettingChoice{{Value: "x"}}},
			{
				Key: "prompt_suggestions", Label: "Suggested messages",
				Choices: []slash.SettingChoice{{Value: "auto", Does: "when cheap"}, {Value: "off", Does: "never"}},
				Value:   func() string { return value },
				Set:     func(_ context.Context, v string) (string, error) { value = v; return "now " + v, nil },
			},
		}}), &value
	}
	for _, tc := range []struct{ line, want, value string }{
		{"/config", "Suggested messages: auto (/config prompt_suggestions=auto|off)", "auto"},
		{"/config Prompt_Suggestions = OFF", "now off", "off"},
		{"/config suggested messages=off", "now off", "off"},
		{"/config ui.other=y", "usage: /config ui.other=x", "auto"},
		{"/config other=y", "usage: /config ui.other=x", "auto"},
		{"/config prompt_suggestions=maybe", "usage: /config prompt_suggestions=auto|off", "auto"},
		{"/config nosuch=1", `unknown setting "nosuch"; there are `, "auto"},
		{"/config off", `unknown setting "off"`, "auto"},
	} {
		t.Run(tc.line, func(t *testing.T) {
			t.Parallel()
			sr, value := newRouter(nil)
			res, err := sr.Dispatch(context.Background(), tc.line)
			got := res.Output
			if err != nil {
				got = err.Error()
			}
			if !strings.Contains(got, tc.want) || *value != tc.value {
				t.Errorf("got %q and value %q, want %q and %q", got, *value, tc.want, tc.value)
			}
		})
	}

	t.Run("picked", func(t *testing.T) {
		t.Parallel()
		d := &scriptDialogs{picks: []pickAnswer{{idx: 1}, {idx: 1}}}
		sr, value := newRouter(d)
		res, err := sr.Dispatch(context.Background(), "/config")
		if err != nil || res.Output != "now off" || *value != "off" {
			t.Fatalf("got %q, %v and value %q", res.Output, err, *value)
		}
		if len(d.items) != 2 || d.items[0][1].Note != "auto" || !d.items[1][0].Current || d.items[1][1].Note != "never" {
			t.Errorf("shown: %+v", d.items)
		}
	})
}

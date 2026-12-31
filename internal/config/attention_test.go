package config

import "testing"

func TestAttentionNotifyEnv(t *testing.T) {
	for env, want := range map[string]bool{
		"": false, "false": false, "0": false, "off": false, "no": false, "junk": false, "tru": false,
		"true": true, "TRUE": true, " true ": true, "1": true, "yes": true, "on": true,
	} {
		t.Setenv("CONSOLE_ATTENTION_NOTIFY", env)
		c := FromEnv()
		if c.AttentionNotify != want {
			t.Errorf("CONSOLE_ATTENTION_NOTIFY=%q: AttentionNotify = %v, want %v", env, c.AttentionNotify, want)
		}
		if err := c.Validate(); err != nil {
			t.Errorf("CONSOLE_ATTENTION_NOTIFY=%q: Validate: %v", env, err)
		}
	}
	if Default().AttentionNotify {
		t.Error("Default() has attention notifications on")
	}
}

package initcfg

import (
	"slices"
	"testing"
)

func TestPreparedAgentPathKeepsEffectiveSuffix(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		inherited, extra, secrets []string
		suffix                    string
	}{
		{"default", nil, nil, nil, ":" + DefaultPath},
		{"image", []string{"PATH=/image/bin"}, nil, nil, ":/image/bin"},
		{"literal", []string{"PATH=/image/bin"}, []string{"PATH=/profile/bin"}, nil, ":/profile/bin"},
		{"secret", []string{"PATH=/image/bin"}, []string{"PATH=/profile/bin"}, []string{"PATH=/secret/bin"}, ":/secret/bin"},
		{"empty", nil, []string{"PATH="}, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const prefix = "/paddock/prepared/selected/bin"
			cfg := Config{Env: tc.extra, BinPaths: []string{prefix}}
			env, err := cfg.AgentEnv(tc.inherited, tc.secrets)
			if err != nil || !slices.Contains(env, "PATH="+prefix+tc.suffix) {
				t.Fatalf("prepared PATH: %v, %v", env, err)
			}
			if !slices.Equal(cfg.Env, tc.extra) || slices.Contains(cfg.Env, "PATH=/secret/bin") {
				t.Fatal("returned effective PATH changed the launch configuration")
			}
		})
	}
}

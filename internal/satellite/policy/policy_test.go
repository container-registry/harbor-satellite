package policy

import (
	"testing"

	"github.com/container-registry/harbor-satellite/pkg/config"
	"github.com/stretchr/testify/require"
)

func TestParseRule(t *testing.T) {
	r, err := parseRule(config.ProxyPolicyRule{
		Pattern: " docker.io/library/*:v1.* ",
		Action:  " ALLOW ",
	})
	require.NoError(t, err)
	require.Equal(t, "docker.io/library/*:v1.*", r.raw)
	require.Equal(t, []string{"docker.io", "library", "*"}, r.repoParts)
	require.Equal(t, "v1.*", r.tagPattern)
	require.Equal(t, config.ProxyPolicyActionAllow, r.action)
}

func TestParseRuleErrors(t *testing.T) {
	tests := []struct {
		name    string
		raw     config.ProxyPolicyRule
		wantErr string
	}{
		{
			name:    "empty pattern",
			raw:     config.ProxyPolicyRule{Pattern: "   ", Action: config.ProxyPolicyActionAllow},
			wantErr: "must not be empty",
		},
		{
			name:    "invalid glob pattern",
			raw:     config.ProxyPolicyRule{Pattern: "library/[bad", Action: config.ProxyPolicyActionAllow},
			wantErr: "invalid pattern",
		},
		{
			name:    "invalid action",
			raw:     config.ProxyPolicyRule{Pattern: "library/*", Action: "block"},
			wantErr: "invalid action",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseRule(tc.raw)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestBuildTable(t *testing.T) {
	empty, err := buildTable(config.ProxyPolicyConfig{})
	require.NoError(t, err)
	require.False(t, empty.configured)

	tbl, err := buildTable(config.ProxyPolicyConfig{
		Rules: []config.ProxyPolicyRule{
			{Pattern: "library/*", Action: config.ProxyPolicyActionAllow},
		},
	})
	require.NoError(t, err)
	require.True(t, tbl.configured)
	require.Equal(t, config.ProxyPolicyActionDeny, tbl.defaultAction)
	require.Len(t, tbl.rules, 1)
}

func TestBuildTableErrors(t *testing.T) {
	tests := []struct {
		name    string
		cfg     config.ProxyPolicyConfig
		wantErr string
	}{
		{
			name:    "invalid default action",
			cfg:     config.ProxyPolicyConfig{Default: "drop"},
			wantErr: "invalid default action",
		},
		{
			name: "invalid rule",
			cfg: config.ProxyPolicyConfig{
				Rules: []config.ProxyPolicyRule{{Pattern: "", Action: config.ProxyPolicyActionAllow}},
			},
			wantErr: "rule[0]",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildTable(tc.cfg)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestEvaluatorEvaluate(t *testing.T) {
	eval, err := NewEvaluator(config.ProxyPolicyConfig{
		Default: config.ProxyPolicyActionDeny,
		Rules: []config.ProxyPolicyRule{
			{Pattern: "**/nginx:latest", Action: config.ProxyPolicyActionDeny},
			{Pattern: "docker.io/library/*", Action: config.ProxyPolicyActionAllow},
			{Pattern: "docker.io/library/redis:7", Action: config.ProxyPolicyActionDeny},
		},
	})
	require.NoError(t, err)

	tests := []struct {
		name        string
		imageRef    string
		wantAllowed bool
		wantPattern string
	}{
		{
			name:        "first match deny wins over later allow",
			imageRef:    "docker.io/library/nginx:latest",
			wantAllowed: false,
			wantPattern: "**/nginx:latest",
		},
		{
			name:        "first match allow wins over later deny",
			imageRef:    "docker.io/library/redis:7",
			wantAllowed: true,
			wantPattern: "docker.io/library/*",
		},
		{
			name:        "unmatched hits default deny",
			imageRef:    "gcr.io/other/app:v1",
			wantAllowed: false,
			wantPattern: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := eval.Evaluate(tc.imageRef)
			require.Equal(t, tc.wantAllowed, d.Allowed)
			require.Equal(t, tc.wantPattern, d.MatchedPattern)
		})
	}
}

func TestEvaluatorReload(t *testing.T) {
	eval, err := NewEvaluator(config.ProxyPolicyConfig{
		Default: config.ProxyPolicyActionDeny,
		Rules:   []config.ProxyPolicyRule{{Pattern: "library/*", Action: config.ProxyPolicyActionAllow}},
	})
	require.NoError(t, err)
	require.True(t, eval.Evaluate("library/alpine:3").Allowed)

	// Invalid reload must leave existing rule table intact.
	require.Error(t, eval.Reload(config.ProxyPolicyConfig{Default: "invalid"}))
	require.True(t, eval.Evaluate("library/alpine:3").Allowed)

	// Valid reload swaps atomically.
	require.NoError(t, eval.Reload(config.ProxyPolicyConfig{Default: config.ProxyPolicyActionDeny}))
	require.False(t, eval.Evaluate("library/alpine:3").Allowed)
}

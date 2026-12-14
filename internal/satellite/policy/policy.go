package policy

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"sync/atomic"

	"github.com/container-registry/harbor-satellite/pkg/config"
)

type Decision struct {
	Allowed        bool
	MatchedPattern string
	Reason         string
}

type rule struct {
	raw           string
	repoParts     []string
	tagPattern    string
	digestPattern string
	action        config.ProxyPolicyAction
}

type ruleTable struct {
	configured    bool
	defaultAction config.ProxyPolicyAction
	rules         []rule
}

type Evaluator struct {
	table atomic.Pointer[ruleTable]
}

func normalizeAction(action config.ProxyPolicyAction) config.ProxyPolicyAction {
	return config.ProxyPolicyAction(strings.ToLower(strings.TrimSpace(string(action))))
}

func parseRule(raw config.ProxyPolicyRule) (rule, error) {
	pattern := strings.TrimSpace(raw.Pattern)
	action := normalizeAction(raw.Action)

	if pattern == "" {
		return rule{}, errors.New("policy rule pattern must not be empty")
	}
	for _, segment := range strings.Split(pattern, "/") {
		if _, err := path.Match(segment, ""); err != nil {
			return rule{}, fmt.Errorf("invalid pattern %q: %w", pattern, err)
		}
	}
	if action != config.ProxyPolicyActionAllow && action != config.ProxyPolicyActionDeny {
		return rule{}, fmt.Errorf("invalid action %q", action)
	}

	repo, tag, digest := splitImageRef(pattern)
	return rule{
		raw:           pattern,
		repoParts:     strings.Split(repo, "/"),
		tagPattern:    tag,
		digestPattern: digest,
		action:        action,
	}, nil
}

func buildTable(cfg config.ProxyPolicyConfig) (*ruleTable, error) {
	if cfg.Default == "" && len(cfg.Rules) == 0 {
		return &ruleTable{configured: false}, nil
	}

	defaultAction := normalizeAction(cfg.Default)
	if defaultAction == "" {
		defaultAction = config.ProxyPolicyActionDeny
	}
	if defaultAction != config.ProxyPolicyActionAllow && defaultAction != config.ProxyPolicyActionDeny {
		return nil, fmt.Errorf("invalid default action %q", defaultAction)
	}

	rules := make([]rule, 0, len(cfg.Rules))
	for i, raw := range cfg.Rules {
		r, err := parseRule(raw)
		if err != nil {
			return nil, fmt.Errorf("rule[%d]: %w", i, err)
		}
		rules = append(rules, r)
	}

	return &ruleTable{
		configured:    true,
		defaultAction: defaultAction,
		rules:         rules,
	}, nil
}

func NewEvaluator(cfg config.ProxyPolicyConfig) (*Evaluator, error) {
	e := &Evaluator{}
	if err := e.Reload(cfg); err != nil {
		return nil, err
	}

	return e, nil
}

func (e *Evaluator) Reload(cfg config.ProxyPolicyConfig) error {
	next, err := buildTable(cfg)
	if err != nil {
		return err
	}

	e.table.Store(next)
	return nil
}

func (r rule) matches(refRepoParts []string, refTag, refDigest string) bool {
	matchedRepo, err := matchSegments(r.repoParts, refRepoParts)
	if err != nil || !matchedRepo {
		return false
	}
	if r.tagPattern != "" {
		if refTag == "" {
			return false
		}
		ok, err := path.Match(r.tagPattern, refTag)
		if err != nil || !ok {
			return false
		}
	}
	if r.digestPattern != "" {
		if refDigest == "" {
			return false
		}
		ok, err := path.Match(r.digestPattern, refDigest)
		return err == nil && ok
	}

	return true
}

func (e *Evaluator) Evaluate(imageRef string) Decision {
	table := e.table.Load()
	if table == nil || !table.configured {
		return Decision{Allowed: true, Reason: "no proxy policy configured"}
	}

	refRepo, refTag, refDigest := splitImageRef(imageRef)
	refRepoParts := strings.Split(refRepo, "/")

	for _, r := range table.rules {
		if !r.matches(refRepoParts, refTag, refDigest) {
			continue
		}
		return Decision{
			Allowed:        r.action == config.ProxyPolicyActionAllow,
			MatchedPattern: r.raw,
			Reason:         fmt.Sprintf("matched rule %q (%s)", r.raw, r.action),
		}
	}

	return Decision{
		Allowed: table.defaultAction == config.ProxyPolicyActionAllow,
		Reason:  fmt.Sprintf("default policy (%s)", table.defaultAction),
	}
}

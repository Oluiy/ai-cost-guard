// Keeping ${VAR} references when Save rewrites a config file. Load expands
// them, so a loaded Config holds the real secrets. Writing those back would
// put provider keys in the file in plain text and freeze them: changing the
// variable later would do nothing. So Save puts the ${VAR} text back
// wherever the value it stands for is unchanged.
//
// Only values present in the original file are restored, so a value must
// never be derived from a secret into another field: work it out where it
// is used instead (see BudgetRedisURL).

package config

import (
	"bytes"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// Placeholders stand in for ${VAR} while the original text is parsed,
// because "{api_key: ${VAR}}" is not valid YAML until it is substituted.
const (
	envRefOpen  = "__FITGUARD_ENV_"
	envRefClose = "_REF__"
)

func hideEnvRefs(s string) string {
	return bracedEnvVarPattern.ReplaceAllString(s, envRefOpen+"${1}"+envRefClose)
}

func showEnvRefs(s string) string {
	var b strings.Builder
	for {
		i := strings.Index(s, envRefOpen)
		if i < 0 {
			break
		}
		rest := s[i+len(envRefOpen):]
		j := strings.Index(rest, envRefClose)
		if j < 0 {
			break
		}
		b.WriteString(s[:i] + "${" + rest[:j] + "}")
		s = rest[j+len(envRefClose):]
	}
	b.WriteString(s)
	return b.String()
}

// marshalKeepingEnvRefs renders cfg as YAML, restoring the ${VAR}
// references from the text it was loaded from.
func marshalKeepingEnvRefs(cfg *Config) ([]byte, error) {
	if !bracedEnvVarPattern.Match(cfg.source) {
		return yaml.Marshal(cfg)
	}
	var orig, out yaml.Node
	if err := yaml.Unmarshal([]byte(hideEnvRefs(string(cfg.source))), &orig); err != nil {
		// Refuse rather than fall back: the fallback would write secrets.
		return nil, fmt.Errorf("re-reading the original config to keep its ${VAR} references: %w", err)
	}
	if err := out.Encode(cfg); err != nil {
		return nil, err
	}
	if len(orig.Content) > 0 {
		restoreEnvRefs(&out, orig.Content[0])
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(4)
	if err := enc.Encode(&out); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// restoreEnvRefs walks the new document alongside the original one and
// puts back each reference whose value is unchanged.
func restoreEnvRefs(out, orig *yaml.Node) {
	if orig.Kind == yaml.AliasNode {
		orig = orig.Alias
	}
	if out.Kind != orig.Kind {
		return
	}
	switch out.Kind {
	case yaml.ScalarNode:
		restoreScalar(out, orig)
	case yaml.MappingNode:
		for i := 0; i+1 < len(out.Content); i += 2 {
			key, val := out.Content[i], out.Content[i+1]
			for j := 0; j+1 < len(orig.Content); j += 2 {
				// Keys are matched by expanded value: a virtual key can
				// itself be written as ${TEAM_KEY}.
				if expandNode(orig.Content[j]) != key.Value {
					continue
				}
				restoreScalar(key, orig.Content[j])
				restoreEnvRefs(val, orig.Content[j+1])
				break
			}
		}
	case yaml.SequenceNode:
		// Matched by content, not position: removing the first entry must
		// not detach every later one from its reference.
		for _, item := range out.Content {
			for _, cand := range orig.Content {
				if sameListItem(item, cand) {
					restoreEnvRefs(item, cand)
					break
				}
			}
		}
	}
}

// sameListItem pairs list entries: scalars by value, mappings by their
// first field (a dashboard user's username).
func sameListItem(out, orig *yaml.Node) bool {
	if out.Kind != orig.Kind {
		return false
	}
	switch out.Kind {
	case yaml.ScalarNode:
		return out.Value == expandNode(orig)
	case yaml.MappingNode:
		if len(out.Content) < 2 {
			return false
		}
		for j := 0; j+1 < len(orig.Content); j += 2 {
			if orig.Content[j].Value == out.Content[0].Value {
				return expandNode(orig.Content[j+1]) == out.Content[1].Value
			}
		}
	}
	return false
}

// expandNode is the value an original scalar had once loaded.
func expandNode(n *yaml.Node) string {
	return expandBracedEnvVars(showEnvRefs(n.Value))
}

// restoreScalar writes orig's ${VAR} text into out when it still expands
// to out's value. A changed value keeps the new literal.
func restoreScalar(out, orig *yaml.Node) {
	if orig.Kind != yaml.ScalarNode || !strings.Contains(orig.Value, envRefOpen) || expandNode(orig) != out.Value {
		return
	}
	// Same quoting as the original, so a plain ${PORT} still loads as a
	// number and a quoted one still loads as a string.
	out.Value = showEnvRefs(orig.Value)
	out.Style = orig.Style
	out.Tag = ""
}

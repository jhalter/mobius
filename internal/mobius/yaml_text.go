package mobius

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// yamlText is a string on its way into a YAML file. yaml.v3 cannot read back all that it writes
// for a plain string. One that holds a line feed is written as a block, which loses the line
// feeds it begins with and, when its first line begins with a tab, cannot be loaded at all. The
// map key "<<" is written bare and read back as a merge key, which cannot be loaded either. Such
// a string is written in double quotes, which keep any text. Every other string is left to
// yaml.v3, so the files look as they always have.
type yamlText string

func (s yamlText) MarshalYAML() (any, error) {
	text := string(s)
	// yaml.v3 writes text that is not UTF-8 as base64, which holds anything.
	if utf8.ValidString(text) && (strings.Contains(text, "\n") || text == "<<") {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: text, Style: yaml.DoubleQuotedStyle}, nil
	}
	return text, nil
}

// yamlTextKeys returns m with its keys as yamlText, for writing to a YAML file.
func yamlTextKeys[V any](m map[string]V) map[yamlText]V {
	if m == nil {
		return nil
	}
	keyed := make(map[yamlText]V, len(m))
	for key, value := range m {
		keyed[yamlText(key)] = value
	}
	return keyed
}

// marshalYAML returns v as YAML that is known to load: a file that cannot be read back would
// stop the server at its next start, so nothing is written in place of one that can.
func marshalYAML[T any](v T) ([]byte, error) {
	out, err := yaml.Marshal(v)
	if err != nil {
		return nil, err
	}
	var readBack T
	if err := yaml.Unmarshal(out, &readBack); err != nil {
		return nil, fmt.Errorf("the YAML to be written cannot be read back: %w", err)
	}
	return out, nil
}

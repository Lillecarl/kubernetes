/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package internal

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"io"

	yaml "go.yaml.in/yaml/v3"
)

// JSONToYAMLNode returns the node that yaml.Unmarshal gives for the document,
// without positions and styles, in less time. Only the line breaks U+0085,
// U+2028 and U+2029 inside a string differ: here they stay what they are, and
// YAML can turn them into a space.
func JSONToYAMLNode(json []byte) (*yaml.Node, error) {
	// YAML nodes keep duplicate names, and the caller decides about them.
	dec := jsontext.NewDecoder(bytes.NewBuffer(json), jsontext.AllowDuplicateNames(true))
	node, err := readNode(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.ReadToken(); err != io.EOF {
		return nil, errors.New("data after the document")
	}
	return node, nil
}

func readNode(dec *jsontext.Decoder) (*yaml.Node, error) {
	token, err := dec.ReadToken()
	if err != nil {
		return nil, err
	}
	node := &yaml.Node{Kind: yaml.ScalarNode}
	switch token.Kind() {
	case '{':
		node.Kind, node.Tag = yaml.MappingNode, "!!map"
	case '[':
		node.Kind, node.Tag = yaml.SequenceNode, "!!seq"
	case '"':
		node.Tag, node.Value = "!!str", token.String()
		return node, nil
	default:
		node.Value = token.String()
		// The tag of a number depends on its form and size.
		node.Tag = node.ShortTag()
		return node, nil
	}
	for dec.PeekKind() != '}' && dec.PeekKind() != ']' {
		child, err := readNode(dec)
		if err != nil {
			return nil, err
		}
		node.Content = append(node.Content, child)
	}
	_, err = dec.ReadToken()
	return node, err
}

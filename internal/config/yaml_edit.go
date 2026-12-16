package config

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

// Patch only changes between the two normalized configs. Updating the original
// tree keeps key order, comments, and implicit defaults in the user's file.
func editYAML(payload []byte, before, after Config, positions []int) ([]byte, error) {
	var doc, old, next yaml.Node
	if err := yaml.Unmarshal(payload, &doc); err != nil {
		return nil, err
	}
	if err := old.Encode(before); err != nil {
		return nil, err
	}
	if err := next.Encode(after); err != nil {
		return nil, err
	}
	patchNode(doc.Content[0], &old, &next, positions)
	result, err := encodeYAML(&doc)
	if err != nil {
		return nil, err
	}
	parsed, err := ParseSingleFile("edited config", result)
	if err != nil {
		return nil, err
	}
	got, err := MarshalCanonical(parsed)
	if err != nil {
		return nil, err
	}
	want, err := MarshalCanonical(after)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(got, want) {
		return nil, fmt.Errorf("edited YAML does not match the requested config; file unchanged")
	}
	return result, nil
}

func field(mapping *yaml.Node, key string) *yaml.Node {
	if mapping != nil && mapping.Kind == yaml.MappingNode {
		for i := 0; i < len(mapping.Content); i += 2 {
			if mapping.Content[i].Value == key {
				return mapping.Content[i+1]
			}
		}
	}
	return nil
}

func patchNode(dst, old, next *yaml.Node, positions []int) {
	if reflect.DeepEqual(old, next) {
		return
	}
	if dst.Kind == next.Kind && next.Kind == yaml.MappingNode {
		var kept []*yaml.Node
		for i := 0; i < len(dst.Content); i += 2 {
			key, value := dst.Content[i], dst.Content[i+1]
			prev, want := field(old, key.Value), field(next, key.Value)
			if want == nil && prev != nil {
				copyRemovedComments(dst, key)
				copyRemovedComments(dst, value)
				continue
			}
			if want != nil {
				var sourcePositions []int
				if key.Value == "sources" {
					sourcePositions = positions
				}
				patchNode(value, prev, want, sourcePositions)
			}
			kept = append(kept, key, value)
		}
		dst.Content = kept
		for i := 0; i < len(next.Content); i += 2 {
			key, value := next.Content[i], next.Content[i+1]
			if field(dst, key.Value) == nil && !reflect.DeepEqual(field(old, key.Value), value) {
				dst.Content = append(dst.Content, key, value)
			}
		}
		return
	}
	if dst.Kind == next.Kind && next.Kind == yaml.SequenceNode && old != nil {
		// Match sources/jobs by ID and retained arguments by value, so their
		// comments follow them when a preceding entry is removed.
		matches := make([]int, len(next.Content))
		used := make([]bool, len(dst.Content))
		for i, want := range next.Content {
			matches[i] = -1
			if positions != nil {
				if j := positions[i] - 1; j >= 0 && j < len(used) && j < len(old.Content) {
					matches[i], used[j] = j, true
				}
				continue
			}
			for j, entry := range old.Content {
				if j < len(used) && !used[j] && sequenceKey(entry) == sequenceKey(want) {
					matches[i], used[j] = j, true
					break
				}
			}
		}
		// Reserve exact matches before pairing renamed entries in their old order.
		var items []*yaml.Node
		for i, want := range next.Content {
			index := matches[i]
			if positions == nil && index < 0 && len(next.Content) == len(old.Content) {
				for j, taken := range used {
					if !taken && j < len(old.Content) {
						index, used[j] = j, true
						break
					}
				}
			}
			if index < 0 {
				items = append(items, want)
				continue
			}
			item := dst.Content[index]
			patchNode(item, old.Content[index], want, nil)
			items = append(items, item)
		}
		for i, item := range dst.Content {
			if !used[i] && item.Kind == yaml.ScalarNode {
				copyRemovedComments(dst, item)
			}
		}
		dst.Content = items
		return
	}
	next.HeadComment, next.LineComment, next.FootComment = dst.HeadComment, dst.LineComment, dst.FootComment
	*dst = *next
}

func sequenceKey(node *yaml.Node) string {
	if id := field(node, "id"); id != nil {
		return id.Value
	}
	return node.Value
}

func copyRemovedComments(dst, node *yaml.Node) {
	for _, comment := range []string{node.HeadComment, node.LineComment, node.FootComment} {
		if comment != "" {
			dst.FootComment = strings.TrimSpace(dst.FootComment + "\n" + comment)
		}
	}
	for _, child := range node.Content {
		copyRemovedComments(dst, child)
	}
}

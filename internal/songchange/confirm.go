package songchange

import (
	"errors"
	"fmt"
	"io"
	"strings"
)

type Kind string

const (
	Remove  Kind = "remove"
	Replace Kind = "replace"
)

type Item struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
	Kind   Kind   `json:"kind"`
}

type Confirmer func(prompt string, defaultYes bool) (bool, error)

type Decision struct {
	Approved []Item
	Kept     []Item
}

func (item Item) String() string {
	return fmt.Sprintf("%s %q (%s)", item.Kind, item.Path, item.Reason)
}

func Lines(items []Item) []string {
	lines := make([]string, 0, len(items))
	for _, item := range items {
		lines = append(lines, item.String())
	}
	return lines
}

func Confirm(label string, items []Item, ask Confirmer) (Decision, error) {
	if len(items) == 0 {
		return Decision{}, nil
	}
	kept := Decision{Kept: items}
	if ask == nil {
		return kept, nil
	}
	prompt := fmt.Sprintf("[%s] Apply these song file changes?\n%s", label, strings.Join(Lines(items), "\n"))
	yes, err := ask(prompt, false)
	if errors.Is(err, io.EOF) {
		return kept, nil
	}
	if err != nil {
		return kept, err
	}
	if yes {
		return Decision{Approved: items}, nil
	}
	return kept, nil
}

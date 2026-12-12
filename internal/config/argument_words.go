package config

import (
	"fmt"
	"strings"
)

// SplitArgumentWords reads quoted command arguments without interpreting shell
// expansions. scdl forwards its yt-dlp arguments through Python's shlex.split.
func SplitArgumentWords(value string) ([]string, error) {
	var words []string
	var word strings.Builder
	var quote byte
	started := false
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case c == '\\' && quote != '\'':
			if i+1 == len(value) {
				return nil, fmt.Errorf("trailing escape")
			}
			if quote == 0 || value[i+1] == quote || value[i+1] == '\\' {
				i++
				c = value[i]
			}
			word.WriteByte(c)
			started = true
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				word.WriteByte(c)
			}
		case c == '\'' || c == '"':
			quote = c
			started = true
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			if started {
				words = append(words, word.String())
				word.Reset()
				started = false
			}
		default:
			word.WriteByte(c)
			started = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote")
	}
	if started {
		words = append(words, word.String())
	}
	return words, nil
}

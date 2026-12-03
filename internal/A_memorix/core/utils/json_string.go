package utils

import (
	"bufio"
	"encoding/json"
	"strconv"
	"unicode/utf8"
)

// WriteJSONString writes one string with encoding/json's escaping rules.
func WriteJSONString(w *bufio.Writer, value string, escapeHTML bool) error {
	for _, c := range value {
		if c < 0x20 || c == '"' || c == '\\' || c == '\u2028' || c == '\u2029' ||
			(c == utf8.RuneError && !utf8.ValidString(value)) ||
			(escapeHTML && (c == '<' || c == '>' || c == '&')) {
			if escapeHTML {
				raw, err := json.Marshal(value)
				if err != nil {
					return err
				}
				_, err = w.Write(raw)
				return err
			}
			// json.Encoder appends a newline. Keep it outside the destination.
			var encoded appendBuffer
			encoder := json.NewEncoder(&encoded)
			encoder.SetEscapeHTML(false)
			if err := encoder.Encode(value); err != nil {
				return err
			}
			_, err := w.Write(encoded[:len(encoded)-1])
			return err
		}
	}
	w.WriteByte('"')
	w.WriteString(value)
	return w.WriteByte('"')
}

type appendBuffer []byte

func (b *appendBuffer) Write(p []byte) (int, error) {
	*b = append(*b, p...)
	return len(p), nil
}

func WriteJSONInteger(w *bufio.Writer, value int64) error {
	var digits [20]byte
	_, err := w.Write(strconv.AppendInt(digits[:0], value, 10))
	return err
}

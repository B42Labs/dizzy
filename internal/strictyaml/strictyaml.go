// Package strictyaml decodes the YAML of a scenario file so that a mistake in it
// fails loudly instead of being silently ignored.
package strictyaml

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"gopkg.in/yaml.v3"
)

// Unmarshal decodes the first YAML document of data into out, as yaml.Unmarshal
// does. It also rejects what yaml.Unmarshal drops without an error: a key out
// has no field for, a key that is null, and a list item that is null, such as a
// "-" with nothing behind it.
//
// Any other null, such as a key written without a value, leaves what out already
// holds, and so does an empty document. A caller that fills out with defaults
// therefore keeps the default of every key the document gives no value.
func Unmarshal(data []byte, out any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(out); err != nil && !errors.Is(err, io.EOF) {
		return err
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	return rejectNulls(&doc)
}

// rejectNulls returns an error for the first null below n that is a mapping key
// or a list item.
func rejectNulls(n *yaml.Node) error {
	for i, child := range n.Content {
		null := child.ShortTag() == "!!null"
		switch {
		case null && n.Kind == yaml.SequenceNode:
			return fmt.Errorf("yaml: line %d: list item has no value", child.Line)
		case null && n.Kind == yaml.MappingNode && i%2 == 0:
			return fmt.Errorf("yaml: line %d: mapping key is null", child.Line)
		}
		if err := rejectNulls(child); err != nil {
			return err
		}
	}
	return nil
}

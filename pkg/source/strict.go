package source

import (
	"bytes"
	"errors"
	"io"

	"gopkg.in/yaml.v3"
)

// commonKeys are decoded by Spec itself and ignored by plug-ins.
var commonKeys = map[string]bool{"type": true, "name": true, "required": true}

// decodeStrict decodes n into v and rejects unknown fields, except the
// common keys handled by Spec.
func decodeStrict(n *yaml.Node, v any) error {
	clean := *n
	if n.Kind == yaml.MappingNode {
		clean.Content = nil
		for i := 0; i+1 < len(n.Content); i += 2 {
			if commonKeys[n.Content[i].Value] {
				continue
			}
			clean.Content = append(clean.Content, n.Content[i], n.Content[i+1])
		}
	}
	raw, err := yaml.Marshal(&clean)
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(v); err != nil {
		// An empty mapping decodes to EOF; that is fine.
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return nil
}

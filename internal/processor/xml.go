package processor

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ParseFe verifies the document is well-formed XML whose root element is <Fe>.
// It stops at the first problem and never trusts the payload.
func ParseFe(data []byte) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return errors.New("XML vacío")
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	rootSeen := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("XML malformado: %w", err)
		}
		if se, ok := tok.(xml.StartElement); ok && !rootSeen {
			rootSeen = true
			if !strings.EqualFold(se.Name.Local, "Fe") {
				return fmt.Errorf("elemento raíz %q: se esperaba <Fe>", se.Name.Local)
			}
		}
	}
	if !rootSeen {
		return errors.New("XML sin elemento raíz")
	}
	return nil
}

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

// HasIncludeAttachments reports whether the <Fe> XML contains
// <Adicionales><IncluirAdjuntos>true</IncluirAdjuntos></Adicionales> (case-insensitive).
func HasIncludeAttachments(data []byte) (bool, error) {
	if err := ParseFe(data); err != nil {
		return false, err
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	var stack []string
	var text strings.Builder
	capturing := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return false, fmt.Errorf("XML malformado: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			stack = append(stack, t.Name.Local)
			n := len(stack)
			if n >= 2 && strings.EqualFold(stack[n-2], "Adicionales") && strings.EqualFold(stack[n-1], "IncluirAdjuntos") {
				capturing = true
				text.Reset()
			}
		case xml.CharData:
			if capturing {
				text.Write(t)
			}
		case xml.EndElement:
			if capturing {
				if strings.EqualFold(strings.TrimSpace(text.String()), "true") {
					return true, nil
				}
				capturing = false
				text.Reset()
			}
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}
	return false, nil
}

package services

import (
	"errors"
	"strings"
	"testing"
)

func TestParseOPMLEncodings(t *testing.T) {
	doc := func(encoding, title string) []byte {
		return []byte(`<?xml version="1.0" encoding="` + encoding + `"?>` +
			`<opml version="1.0"><body><outline text="` + title + `" xmlUrl="https://example.com/feed"/></body></opml>`)
	}
	tests := []struct {
		name string
		data []byte
		want string
	}{
		{"UTF-8", doc("UTF-8", "Café"), "Café"},
		{"ISO-8859-1", doc("ISO-8859-1", "Caf\xe9"), "Café"},
		{"Windows-1252", doc("windows-1252", "\x93Caf\xe9\x94"), "“Café”"},
		{"Shift_JIS", doc("Shift_JIS", "\x93\xfa\x96\x7b"), "日本"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opml, err := parseOPML(tt.data)
			if err != nil {
				t.Fatalf("parseOPML: %v", err)
			}
			if len(opml.Body.Outlines) != 1 {
				t.Fatalf("got %d outlines, want 1", len(opml.Body.Outlines))
			}
			got := opml.Body.Outlines[0]
			if got.Text != tt.want || got.XMLURL != "https://example.com/feed" {
				t.Errorf("got %q at %q, want %q", got.Text, got.XMLURL, tt.want)
			}
		})
	}

	t.Run("unknown encoding is invalid OPML", func(t *testing.T) {
		if _, err := parseOPML(doc("no-such-encoding", "Feed")); !errors.Is(err, ErrInvalidOPML) {
			t.Errorf("got %v, want ErrInvalidOPML", err)
		}
	})

	t.Run("repeated encoding declarations are invalid OPML", func(t *testing.T) {
		data := []byte(strings.Repeat(`<?xml version="1.0" encoding="ISO-8859-1"?>`, 2000) + `<opml><body/></opml>`)
		if _, err := parseOPML(data); !errors.Is(err, ErrInvalidOPML) {
			t.Errorf("got %v, want ErrInvalidOPML", err)
		}
	})
}

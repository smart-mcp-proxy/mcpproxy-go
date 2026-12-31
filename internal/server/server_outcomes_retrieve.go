package server

import (
	"encoding/json"
	"maps"
	"sort"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/truncate"
)

const (
	unavailableServersKey     = "unavailable_servers"
	unavailableServersMoreKey = "unavailable_servers_more"
	usageInstructionsKey      = "usage_instructions"
)

// zeroResultOutcomeNote goes in front of the usage guide when a search found
// nothing and a server is unavailable (Spec 128 FR-006).
const zeroResultOutcomeNote = "The tool may belong to a server listed in unavailable_servers: " +
	"report its status to the user instead of rephrasing the query. "

// withOutcomes returns a copy of response with the outcome keys. The count is
// absent when it is 0.
func withOutcomes(response map[string]interface{}, entries []serverOutcome, more int) map[string]interface{} {
	out := make(map[string]interface{}, len(response)+2)
	maps.Copy(out, response)
	out[unavailableServersKey] = entries
	delete(out, unavailableServersMoreKey)
	if more > 0 {
		out[unavailableServersMoreKey] = more
	}
	return out
}

// marshalWithOutcomes writes the outcome keys and the usage guide before the
// other keys, so that a cut of the text loses tools first. head is the length
// of the part that must survive a cut: the array, the count and, when the
// guide starts with note, the note.
func marshalWithOutcomes(response map[string]interface{}, note string) (text []byte, head int, err error) {
	rest := make(map[string]interface{}, len(response))
	maps.Copy(rest, response)
	text = []byte("{")
	for _, key := range []string{unavailableServersKey, unavailableServersMoreKey, usageInstructionsKey} {
		value, ok := rest[key]
		if !ok {
			continue
		}
		delete(rest, key)
		if len(text) > 1 {
			text = append(text, ',')
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, 0, err
		}
		text = append(append(append(text, '"'), key...), `":`...)
		if key == usageInstructionsKey {
			head = len(text)
			if note != "" {
				quoted, err := json.Marshal(note)
				if err != nil {
					return nil, 0, err
				}
				head += len(quoted) - 1 // the closing quote
			}
		}
		text = append(text, encoded...)
	}
	tail, err := json.Marshal(rest)
	if err != nil {
		return nil, 0, err
	}
	if len(rest) > 0 {
		text = append(text, ',')
	}
	return append(text, tail[1:]...), head, nil
}

// fitOutcomes returns the response text to truncate and the length its cut
// must keep. deliver cuts a text without storing it. When the outcomes do not
// survive the cut, entries are dropped from the end and counted instead. When
// the count does not fit beside the note, the note may be cut; when not even
// the count fits, the full text is cut plainly.
func fitOutcomes(response map[string]interface{}, note string, tr *truncate.Truncator, deliver func(text string, tr *truncate.Truncator) string) (text []byte, protect int, err error) {
	full, head, err := marshalWithOutcomes(response, note)
	if err != nil || tr == nil || !tr.ShouldTruncate(string(full)) {
		return full, 0, err
	}
	entries, _ := response[unavailableServersKey].([]serverOutcome)
	more, _ := response[unavailableServersMoreKey].(int)

	survives := func(text []byte, head int) bool {
		out := deliver(string(text), tr.Protecting(head))
		return len(out) >= head && out[:head] == string(text[:head])
	}
	if survives(full, head) {
		return full, head, nil
	}
	var fitErr error
	try := func(keep int, note string) ([]byte, int) {
		text, head, err := marshalWithOutcomes(withOutcomes(response, entries[:keep], more+len(entries)-keep), note)
		if err != nil {
			fitErr = err
		}
		return text, head
	}
	// The first number of dropped entries that fits.
	drop := 1 + sort.Search(len(entries), func(i int) bool {
		text, head := try(len(entries)-1-i, note)
		return fitErr != nil || survives(text, head)
	})
	if fitErr != nil {
		return nil, 0, fitErr
	}
	if drop <= len(entries) {
		text, head = try(len(entries)-drop, note)
		return text, head, fitErr
	}
	if text, head = try(0, ""); fitErr == nil && survives(text, head) {
		return text, head, nil
	}
	return full, 0, fitErr
}

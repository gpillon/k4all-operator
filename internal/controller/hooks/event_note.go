package hooks

import "unicode/utf8"

// EventNoteLimit is the length the API server takes for the note of an
// Event (events.k8s.io/v1): it refuses a longer one, and the Event is lost.
const EventNoteLimit = 1024

// EventNote is message cut to what the API server takes as a note, on a
// rune boundary, with "..." where it was cut.
func EventNote(message string) string {
	if len(message) <= EventNoteLimit {
		return message
	}
	cut := EventNoteLimit - len("...")
	for cut > 0 && !utf8.RuneStart(message[cut]) {
		cut--
	}
	return message[:cut] + "..."
}

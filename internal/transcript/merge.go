package transcript

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"strings"
)

// Merge returns saved, a session's transcript as it was saved, with what
// only cur, another copy of it, has, and reports whether saved has anything
// that cur lacks. Records are the same if their uuids are; saved's version
// of them stays. Records without a uuid, such as titles and modes, hold
// until the next of their kind, so they stay between the records they were
// between, and are the same if they are equal there. Where each copy goes on
// in its own way, cur's part follows saved's. Lines that can't be read are
// left out, as in Parse.
func Merge(saved, cur []byte) (merged []byte, more bool) {
	old, now := readLines(saved), readLines(cur)
	at := map[string]int{} // where old has each uuid
	for i, l := range old {
		if l.uuid != "" {
			at[l.uuid] = i
		}
	}
	missing := maps.Clone(at)
	var out bytes.Buffer
	write := func(ls ...line) {
		for _, l := range ls {
			out.WriteString(l.text)
			out.WriteByte('\n')
		}
	}
	// upTo writes what follows, in both copies, up to a shared record or the
	// end: a from old, b from now.
	upTo := func(a, b []line) {
		for len(a) > 0 && len(b) > 0 && a[0] == b[0] {
			write(a[0])
			a, b = a[1:], b[1:]
		}
		write(a...)
		rest := b
		for _, l := range a {
			if len(rest) > 0 && l == rest[0] {
				rest = rest[1:]
			} else if l.uuid == "" {
				more = true
			}
		}
		if len(rest) > 0 {
			write(b...)
		}
	}
	next := 0       // the line of old after the last shared record
	var only []line // what now has since then
	for _, l := range now {
		i, shared := at[l.uuid]
		if !shared {
			only = append(only, l)
			continue
		}
		delete(missing, l.uuid)
		if i < next {
			continue // the copies differ in their order
		}
		upTo(old[next:i], only)
		write(old[i])
		next, only = i+1, nil
	}
	upTo(old[next:], only)
	return out.Bytes(), more || len(missing) > 0
}

// line is a line of a transcript, and its record's uuid if it has one.
type line struct{ text, uuid string }

func readLines(data []byte) (ls []line) {
	for _, text := range strings.Split(string(data), "\n") {
		var r struct{ UUID string }
		var bad *json.SyntaxError
		if err := json.Unmarshal([]byte(text), &r); !errors.As(err, &bad) {
			ls = append(ls, line{text, r.UUID})
		}
	}
	return ls
}

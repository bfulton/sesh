package transcript

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// rec makes a record: with a uuid from "u1" or "u1 as the server has it",
// without one from anything else, such as "title A".
func rec(s string) string {
	if id, note, _ := strings.Cut(s, " "); strings.HasPrefix(id, "u") {
		return fmt.Sprintf(`{"type":"user","uuid":%q,"note":%q}`, id, note)
	}
	return fmt.Sprintf(`{"type":%q}`, s)
}

func recs(s string) []byte {
	var b strings.Builder
	for _, r := range strings.FieldsFunc(s, func(c rune) bool { return c == ',' }) {
		b.WriteString(rec(strings.TrimSpace(r)) + "\n")
	}
	return []byte(b.String())
}

func TestMerge(t *testing.T) {
	for _, c := range []struct {
		name, saved, cur, want string
		more                   bool
	}{
		{"the session went on", "A, u1, u2", "A, u1, u2, B, u3", "A, u1, u2, B, u3", false},
		{"nothing new", "A, u1, u2, B", "A, u1, u2, B", "A, u1, u2, B", false},
		{"rebuilt from the last compaction on", "title, u1, u2, mode, u3, u4", "u3 rebuilt, u4 rebuilt, u5", "title, u1, u2, mode, u3, u4, u5", true},
		{"rebuilt without its title", "title, u1, u2", "u1, u2, u3", "title, u1, u2, u3", true},
		{"rebuilt with a turn that wasn't saved", "u1, u2, u5", "u2, u3, u4, u5, u6", "u1, u2, u3, u4, u5, u6", true},
		{"an older copy", "A, u1, B, u2, A, u3", "A, u1, B", "A, u1, B, u2, A, u3", true},
		{"an older copy that went on", "u1, A, u2, B, u3, A", "u1, A, B, u4, A, u5", "u1, A, u2, B, u3, A, B, u4, A, u5", true},
		{"nothing in common", "A, u1", "B, u2", "A, u1, B, u2", true},
		{"another order", "u1, u2, u3, u4", "u1, u3, u2, u5, u4", "u1, u2, u3, u5, u4", false},
		{"a record twice", "u1, u1, u2", "u1, u3, u1, u2, u2", "u1, u1, u3, u2", false},
		{"nothing saved", "", "A, u1", "A, u1", false},
		{"nothing here", "A, u1", "", "A, u1", true},
	} {
		got, more := Merge(recs(c.saved), recs(c.cur))
		if string(got) != string(recs(c.want)) || more != c.more {
			t.Errorf("%s: more = %v, merged:\n%swant %v and:\n%s", c.name, more, got, c.more, recs(c.want))
		}
	}
	// A line cut short, and what isn't a record.
	got, _ := Merge([]byte("\x00\x00\n"+rec("u1")+"\n[1]\n"), []byte(rec("u1")+"\n"+rec("u2")+"\n"+`{"uuid":"u3","mess`))
	if want := rec("u1") + "\n[1]\n" + rec("u2") + "\n"; string(got) != want {
		t.Errorf("damaged lines: merged:\n%swant:\n%s", got, want)
	}
}

// Whatever becomes of a session's copies, a save that merges one loses
// nothing, keeps both orders, and changes nothing when made again.
func TestMergeCopies(t *testing.T) {
	texts := func(data []byte) (all, ids []string) {
		for _, l := range readLines(data) {
			all = append(all, l.text)
			if l.uuid != "" {
				ids = append(ids, l.uuid)
			}
		}
		return all, ids
	}
	within := func(part, whole []string) bool { // in order
		for _, s := range whole {
			if len(part) > 0 && part[0] == s {
				part = part[1:]
			}
		}
		return len(part) == 0
	}
	for seed := range int64(3000) {
		r := rand.New(rand.NewSource(seed))
		n := 0
		goOn := func(data []byte) []byte {
			for range r.Intn(6) {
				next := []string{"A", "B", "C"}[r.Intn(3)]
				if r.Intn(2) == 0 {
					n++
					next = fmt.Sprintf("u%d", n)
				}
				data = append(data, rec(next)+"\n"...)
			}
			return data
		}
		cut := func(data []byte) []byte { // an older copy
			ls := strings.SplitAfter(string(data), "\n")
			return []byte(strings.Join(ls[:r.Intn(len(ls))], ""))
		}
		rebuild := func(data []byte) []byte { // from some record on, with few of those without a uuid
			var b strings.Builder
			ls := readLines(data)
			for _, l := range ls[r.Intn(len(ls)+1):] {
				if l.uuid != "" {
					b.WriteString(rec(l.uuid+" rebuilt") + "\n")
				} else if r.Intn(4) == 0 {
					b.WriteString(l.text + "\n")
				}
			}
			return []byte(b.String())
		}
		copies := [][]byte{goOn(nil)}
		saved, _ := Merge(nil, copies[0])
		for step := range 8 {
			i := r.Intn(len(copies))
			switch r.Intn(4) {
			case 0:
				copies = append(copies, cut(saved))
				i = len(copies) - 1
			case 1:
				copies = append(copies, rebuild(saved))
				i = len(copies) - 1
			}
			copies[i] = goOn(copies[i])
			cur := copies[i]
			got, more := Merge(saved, cur)
			was, wasIDs := texts(saved)
			here, hereIDs := texts(cur)
			all, ids := texts(got)
			fail := func(what string) {
				t.Fatalf("seed %d, step %d: %s\nsaved:\n%scur:\n%smerged (more = %v):\n%s", seed, step, what, saved, cur, more, got)
			}
			if !within(was, all) {
				fail("the save lost something, or its order")
			}
			if !within(hereIDs, ids) {
				fail("the copy lost a record, or its order")
			}
			lines := map[string]int{}
			for _, l := range all {
				lines[l]++
			}
			for _, l := range here {
				if !strings.Contains(l, "uuid") && lines[l] == 0 {
					fail("the copy lost " + l)
				}
			}
			seen := map[string]bool{}
			for _, id := range ids {
				if seen[id] {
					fail("twice: " + id)
				}
				seen[id] = true
			}
			if !more && (!within(wasIDs, hereIDs) || len(all) > len(here)) {
				fail("the save has more than the copy")
			}
			if again, _ := Merge(got, cur); string(again) != string(got) {
				fail("merging again changes it to:\n" + string(again))
			}
			saved = got
		}
	}
}

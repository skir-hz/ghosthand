package unifieddiff

import (
	"cmp"
	"fmt"
	"iter"
	"slices"
	"strings"
)

// Generate yields the lines of a unified diff without context lines, like Python's
// difflib.unified_diff(before, after, n=0). It yields nothing if there is no difference. The lines of the
// input keep their line breaks; one without a line break is followed by the marker for that.
func Generate(oldName, newName string, before, after []string) iter.Seq[string] {
	return func(yield func(string) bool) {
		changes := findChanges(before, after)
		if len(changes) == 0 || !yield("--- "+oldName+"\n") || !yield("+++ "+newName+"\n") {
			return
		}
		body := func(tag string, lines []string) bool {
			for _, line := range lines {
				if !strings.HasSuffix(line, "\n") && !strings.HasSuffix(line, "\r") {
					line += "\n" + noNewlineMarker + "\n"
				}
				if !yield(tag + line) {
					return false
				}
			}
			return true
		}
		for _, c := range changes {
			header := fmt.Sprintf("@@ -%s +%s @@\n", formatRange(c.oldStart, c.oldEnd), formatRange(c.newStart, c.newEnd))
			if !yield(header) || !body("-", before[c.oldStart:c.oldEnd]) || !body("+", after[c.newStart:c.newEnd]) {
				return
			}
		}
	}
}

// formatRange converts a half-open range of line indexes. An empty range names the line before it.
func formatRange(start, end int) string {
	switch end - start {
	case 0:
		return fmt.Sprintf("%d,0", start)
	case 1:
		return fmt.Sprint(start + 1)
	}
	return fmt.Sprintf("%d,%d", start+1, end-start)
}

// change replaces the lines [oldStart, oldEnd) by [newStart, newEnd). At most one of them is empty.
type change struct{ oldStart, oldEnd, newStart, newEnd int }

func findChanges(before, after []string) (changes []change) {
	i, j := 0, 0
	for _, m := range append(newMatcher(before, after).blocks(), match{len(before), len(after), 0}) {
		if i < m.old || j < m.new {
			changes = append(changes, change{i, m.old, j, m.new})
		}
		i, j = m.old+m.size, m.new+m.size
	}
	return changes
}

// popularMinLines is the length from which on lines that make up more than 1% of the new text are
// ignored as anchors of a match.
const popularMinLines = 200

type match struct{ old, new, size int }

// matcher is the algorithm of Python's difflib.SequenceMatcher with its default settings. Other
// algorithms are as good, but choose other lines when there are several ways to describe a change.
type matcher struct {
	old, new  []int   // Lines as numbers; equal lines have the same one.
	positions [][]int // Indexes in new for each line number, ascending. Popular lines have none.
	// lengths[j+1] is the length of the match that ends at new[j] and at the line of old that longest is
	// looking at, and previous is the same for the line before. Both are zero between calls.
	lengths, previous []int
}

func newMatcher(before, after []string) *matcher {
	numbers := map[string]int{}
	number := func(lines []string) []int {
		out := make([]int, len(lines))
		for i, line := range lines {
			id, known := numbers[line]
			if !known {
				id = len(numbers)
				numbers[line] = id
			}
			out[i] = id
		}
		return out
	}
	m := &matcher{old: number(before), new: number(after), lengths: make([]int, len(after)+1), previous: make([]int, len(after)+1)}
	m.positions = make([][]int, len(numbers))
	for j, id := range m.new {
		m.positions[id] = append(m.positions[id], j)
	}
	if len(m.new) >= popularMinLines {
		for id, positions := range m.positions {
			if len(positions) > len(m.new)/100+1 {
				m.positions[id] = nil
			}
		}
	}
	return m
}

// blocks returns all matches in ascending order.
func (m *matcher) blocks() (found []match) {
	for queue := []change{{0, len(m.old), 0, len(m.new)}}; len(queue) > 0; {
		area := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		best := m.longest(area)
		if best.size == 0 {
			continue
		}
		found = append(found, best)
		if area.oldStart < best.old && area.newStart < best.new {
			queue = append(queue, change{area.oldStart, best.old, area.newStart, best.new})
		}
		if oldNext, newNext := best.old+best.size, best.new+best.size; oldNext < area.oldEnd && newNext < area.newEnd {
			queue = append(queue, change{oldNext, area.oldEnd, newNext, area.newEnd})
		}
	}
	slices.SortFunc(found, func(a, b match) int { return cmp.Compare(a.old, b.old) })
	return found
}

// longest returns the first of the longest matches in an area. Popular lines only extend a match.
func (m *matcher) longest(area change) match {
	best := match{area.oldStart, area.newStart, 0}
	var before []int // Where the entries in previous are.
	reset := func() {
		for _, j := range before {
			m.previous[j+1] = 0
		}
	}
	for i := area.oldStart; i < area.oldEnd; i++ {
		positions := m.positions[m.old[i]]
		first, _ := slices.BinarySearch(positions, area.newStart)
		last, _ := slices.BinarySearch(positions, area.newEnd)
		positions = positions[first:last]
		for _, j := range positions {
			size := m.previous[j] + 1
			m.lengths[j+1] = size
			if size > best.size {
				best = match{i - size + 1, j - size + 1, size}
			}
		}
		reset()
		m.lengths, m.previous, before = m.previous, m.lengths, positions
	}
	reset()
	for best.old > area.oldStart && best.new > area.newStart && m.old[best.old-1] == m.new[best.new-1] {
		best.old, best.new, best.size = best.old-1, best.new-1, best.size+1
	}
	for best.old+best.size < area.oldEnd && best.new+best.size < area.newEnd && m.old[best.old+best.size] == m.new[best.new+best.size] {
		best.size++
	}
	return best
}

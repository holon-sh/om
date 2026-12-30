package core

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"iter"
	"strings"
)

type dispatched struct {
	Item
	lastEventID string
}

// readEvents reads body as the HTML Standard's [interpretation] dispatches an event stream, from lastEventID as a
// reconnecting EventSource keeps it. om reads it itself because the Events cursor rests on that interpretation, which
// the readers om could use lose.
//
// [interpretation]: https://html.spec.whatwg.org/multipage/server-sent-events.html#event-stream-interpretation
func readEvents(body io.Reader, lastEventID string, limit int) iter.Seq2[dispatched, error] {
	return func(yield func(dispatched, error) bool) {
		lines := bufio.NewScanner(body)
		lines.Buffer(nil, limit+2)
		lines.Split(splitLines())
		var event Item
		var data strings.Builder
		size := 0
		for first := true; lines.Scan(); first = false {
			line := lines.Text()
			if first {
				line = strings.TrimPrefix(line, "\uFEFF")
			}
			if line == "" {
				if data.Len() != 0 {
					event.Data = strings.TrimSuffix(data.String(), "\n")
					if !yield(dispatched{event, lastEventID}, nil) {
						return
					}
				}
				event, size = Item{}, 0
				data.Reset()
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "event":
				event.Type = value
			case "data":
				data.WriteString(value)
				data.WriteByte('\n')
			case "id":
				if !strings.ContainsRune(value, 0) {
					event.ID, lastEventID = value, value
				}
			default:
				continue
			}
			if size += len(line); size > limit {
				yield(dispatched{}, Oversized)
				return
			}
		}
		if err := lines.Err(); err != nil {
			if errors.Is(err, bufio.ErrTooLong) {
				err = Oversized
			}
			yield(dispatched{}, err)
		}
	}
}

func splitLines() bufio.SplitFunc {
	cr, lf := 0, 0
	return func(data []byte, atEOF bool) (int, []byte, error) {
		cr, lf = seek(data, cr, '\r'), seek(data, lf, '\n')
		i := min(cr, lf)
		if i == len(data) || i == cr && i+1 == len(data) && !atEOF {
			return 0, nil, nil
		}
		next := i + 1
		if next == lf && lf < len(data) {
			next++
		}
		cr, lf = max(cr-next, 0), max(lf-next, 0)
		return next, data[:i], nil
	}
}

func seek(data []byte, from int, end byte) int {
	if i := bytes.IndexByte(data[from:], end); i >= 0 {
		return from + i
	}
	return len(data)
}

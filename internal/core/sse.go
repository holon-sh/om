package core

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"iter"
	"strings"
)

// readEvents reads body as a text/event-stream, as the HTML Standard's [interpretation] dispatches it, for a
// connection that resumed after lastEventID, which seeds the stream's last event ID as a reconnecting EventSource
// keeps it.
//
// om reads the stream itself because the interpretation is what the Events cursor rests on, and a general reader
// loses it: github.com/tmaxmax/go-sse's Read (v0.12.0) dispatches a block that has no data, starts every connection
// with an empty last event ID, and reports only the stream's last event ID, not the id a block set.
//
//   - A block without a data field dispatches nothing. An id it sets still becomes the last event ID.
//   - Item.ID is the id the block itself set; Item.LastEventID is the stream's, which persists across blocks.
//   - A comment, an unknown field and a retry field are read and dropped.
//   - An event whose fields take more than limit bytes ends the range with [Oversized]; a stream that breaks ends it
//     with the read error; a clean end ends it with none.
//
// [interpretation]: https://html.spec.whatwg.org/multipage/server-sent-events.html#event-stream-interpretation
func readEvents(body io.Reader, lastEventID string, limit int) iter.Seq2[Item, error] {
	return func(yield func(Item, error) bool) {
		lines := bufio.NewScanner(body)
		// A line longer than an event may be is an event over the limit, so the buffer holds one such line and its CRLF.
		lines.Buffer(nil, limit+2)
		lines.Split(splitLines)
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
					event.Data, event.LastEventID = strings.TrimSuffix(data.String(), "\n"), lastEventID
					if !yield(event, nil) {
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
				yield(Item{}, Oversized)
				return
			}
		}
		if err := lines.Err(); err != nil {
			if errors.Is(err, bufio.ErrTooLong) {
				err = Oversized
			}
			yield(Item{}, err)
		}
	}
}

// splitLines splits an event stream into lines at each end of line its [format] allows: CRLF, LF or CR. A last line
// with no end belongs to an event the stream never finished, which is not dispatched.
//
// [format]: https://html.spec.whatwg.org/multipage/server-sent-events.html#parsing-an-event-stream
func splitLines(data []byte, atEOF bool) (int, []byte, error) {
	i := bytes.IndexAny(data, "\r\n")
	switch {
	case i < 0, data[i] == '\r' && i+1 == len(data) && !atEOF:
		return 0, nil, nil
	case data[i] == '\r' && i+1 < len(data) && data[i+1] == '\n':
		return i + 2, data[:i], nil
	}
	return i + 1, data[:i], nil
}

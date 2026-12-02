// Command chart reads the lines bench prints, one a run, and writes the README's chart of each server's median
// milliseconds a call, for light and dark pages. It prints the medians and ranges of every measure.
//
// The chart draws as om.holon.tools draws it: each bar grows at a second a millisecond to a cut at 5 ms, a bar past
// the cut breaks there and its stub draws the rest by 30 seconds, and each figure counts what its bar has drawn.
// Without animation, as when a reader prefers reduced motion
// (https://drafts.csswg.org/mediaqueries-5/#prefers-reduced-motion), the chart is whole.
package main

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
)

type theme struct{ page, ink, muted, grid, om, others string }

var themes = map[string]theme{
	"light": {"#ffffff", "#1f2328", "#59636e", "#d1d9e0", "#2a78d6", "#818b98"},
	"dark":  {"#0d1117", "#f0f6fc", "#9198a1", "#3d444d", "#3987e5", "#656c76"},
}

const (
	width, left, right = 760, 232, 112
	top, row, bar      = 12, 38, 20
	plot               = width - left - right

	cut   = 5.0  // milliseconds drawn to scale
	pause = 0.2  // seconds the break takes to appear
	whole = 30.0 // seconds by which a bar past the cut is drawn
	fps   = 30.0 // the most often a figure changes
)

func main() {
	var names []string
	runs := map[string][4][]float64{}
	lines := bufio.NewScanner(os.Stdin)
	for lines.Scan() {
		var name string
		var measured [4]float64
		var failed int
		if _, err := fmt.Sscanf(strings.ReplaceAll(lines.Text(), "\t", " "), "%s %f %f %f %f %d", &name, &measured[0], &measured[1], &measured[2], &measured[3], &failed); err != nil || failed != 0 {
			fmt.Fprintln(os.Stderr, "chart: a run that failed:", lines.Text())
			os.Exit(1)
		}
		server, seen := runs[name]
		if !seen {
			names = append(names, name)
		}
		for i, value := range measured {
			server[i] = append(server[i], value)
		}
		runs[name] = server
	}
	medians := make([]float64, len(names))
	for i, name := range names {
		fmt.Printf("%-30s", name)
		for j, unit := range []string{"ms", "calls/s", "calls/CPU-s", "MB"} {
			measured := slices.Sorted(slices.Values(runs[name][j]))
			figure := "%.0f"
			if j == 0 {
				figure = "%.3f"
			}
			fmt.Printf("  "+figure+" %s ("+figure+" to "+figure+")", measured[len(measured)/2], unit, measured[0], measured[len(measured)-1])
		}
		fmt.Printf("  %d runs\n", len(runs[name][0]))
		milliseconds := slices.Sorted(slices.Values(runs[name][0]))
		medians[i] = milliseconds[len(milliseconds)/2]
	}

	for mode, t := range themes {
		var svg strings.Builder
		height := top + row*len(names) + 12
		fmt.Fprintf(&svg, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="%d" height="%d" role="img" font-family="-apple-system, BlinkMacSystemFont, 'Segoe UI', 'Noto Sans', Helvetica, Arial, sans-serif">`+"\n",
			width, height, width, height)
		svg.WriteString(`<style>.f{opacity:0}@keyframes on{from,to{opacity:1}}@keyframes off{from,to{opacity:0}}` +
			`@keyframes grow{from{clip-path:inset(0 100% 0 0)}to{clip-path:inset(0)}}@media (prefers-reduced-motion:reduce){*{animation:none!important}}</style>` + "\n")
		fmt.Fprintf(&svg, `<line x1="%d" y1="%d" x2="%d" y2="%d" stroke="%s"/>`+"\n", left, top-4, left, top+row*len(names)+4, t.grid)
		for i, name := range names {
			y, fill, weight := float64(top+row*i+(row-bar)/2), t.others, 400
			if i == 0 {
				fill, weight = t.om, 600
			}
			value := medians[i]
			drawn := min(value, cut)
			length := max(drawn/cut*plot, 2)
			radius := min(4, length/2)
			// The label's offset from where it ends, at each moment the bar's growth changes pace.
			moves := []move{{0, -length}, {drawn, 0}}
			end := drawn
			if value > cut {
				// Cut short: the bar runs past the cut, with a hatched break in it, and a stub for the rest.
				end = whole
				rest := end - cut - pause
				length = plot + 30
				moves = []move{{0, -length}, {cut, -22}, {cut + pause, -12}, {end, 0}}
				fmt.Fprintf(&svg, `<rect x="%d" y="%.0f" width="%d" height="%d" fill="%s" style="animation:grow %ss linear"/>`+"\n", left, y, plot+8, bar, fill, seconds(cut))
				for _, x := range []int{left + plot + 9, left + plot + 13} {
					fmt.Fprintf(&svg, `<path d="M%d %.0fl4 -%d" stroke="%s" stroke-width="1.5" style="animation:off %ss"/>`+"\n", x, y+bar, bar, fill, seconds(cut))
				}
				fmt.Fprintf(&svg, `<path d="M%d %.0fh%.0fa4 4 0 0 1 4 4v%da4 4 0 0 1 -4 4h-%.0fz" fill="%s" style="animation:grow %ss linear %ss backwards"/>`+"\n",
					left+plot+18, y, length-plot-22, bar-8, length-plot-22, fill, seconds(rest), seconds(cut+pause))
			} else {
				fmt.Fprintf(&svg, `<path d="M%d %.0fh%.1fa%.1f %.1f 0 0 1 %.1f %.1fv%.1fa%.1f %.1f 0 0 1 -%.1f %.1fh-%.1fz" fill="%s" style="animation:grow %ss linear"/>`+"\n",
					left, y, length-radius, radius, radius, radius, radius, bar-2*radius, radius, radius, radius, radius, length-radius, fill, seconds(drawn))
			}
			fmt.Fprintf(&svg, `<text x="%d" y="%.1f" font-size="14" font-weight="%d" fill="%s" text-anchor="end">%s</text>`+"\n", left-12, y+bar/2+4.5, weight, t.ink, name)

			// The figure beside the bar: what the bar has drawn so far, then the median itself.
			fmt.Fprintf(&svg, `<style>@keyframes m%d{`, i)
			for _, m := range moves {
				fmt.Fprintf(&svg, `%.2f%%{transform:translateX(%.1fpx)}`, m.at/end*100, m.offset)
			}
			fmt.Fprintf(&svg, "}</style>\n")
			// The page's colour around the figure keeps the bar's break from running through it.
			fmt.Fprintf(&svg, `<g transform="translate(%.1f %.1f)" font-size="13" font-weight="%d" fill="%s" stroke="%s" stroke-width="4" paint-order="stroke"><g style="animation:m%d %ss linear">`+"\n",
				left+length+8, y+bar/2+4.5, weight, t.ink, t.page, i, seconds(end))
			counts := figures(drawn, value, end)
			for n, c := range counts {
				next := end
				if n+1 < len(counts) {
					next = counts[n+1].at
				}
				fmt.Fprintf(&svg, `<text class="f" style="animation:on %ss %ss">%s</text>`+"\n", seconds(next-c.at), seconds(c.at), c.text)
			}
			fmt.Fprintf(&svg, `<text style="animation:off %ss">%s</text>`+"\n", seconds(end), written(value))
			svg.WriteString("</g></g>\n")
		}
		svg.WriteString("</svg>\n")
		if err := os.WriteFile(".github/benchmark-"+mode+".svg", []byte(svg.String()), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "chart:", err)
			os.Exit(1)
		}
	}
}

type move struct{ at, offset float64 }

type figure struct {
	at   float64
	text string
}

// figures are what a bar has drawn of value as it grows, to a hundredth of a millisecond: drawn at a second a
// millisecond, then the rest after the break by end. A figure that would show for less than a frame is skipped.
func figures(drawn, value, end float64) []figure {
	var all []figure
	for hundredths := 0.0; hundredths < value*100; hundredths++ {
		ms := hundredths / 100
		at := ms
		if ms > drawn {
			at = drawn + pause + (ms-drawn)/(value-drawn)*(end-drawn-pause)
		}
		text := written(ms)
		if len(all) > 0 && (all[len(all)-1].text == text || at-all[len(all)-1].at < 1/fps) {
			continue
		}
		all = append(all, figure{at, text})
	}
	return all
}

// seconds is a time in seconds as CSS writes it, to a millisecond.
func seconds(s float64) string {
	return strconv.FormatFloat(math.Round(s*1000)/1000, 'f', -1, 64)
}

// written is a time to three figures or more, in microseconds under a millisecond.
func written(ms float64) string {
	value, unit := ms, "ms"
	if ms < 1 {
		value, unit = ms*1000, "µs"
	}
	switch {
	case value < 10:
		return fmt.Sprintf("%.2f %s", value, unit)
	case value < 100:
		return fmt.Sprintf("%.1f %s", value, unit)
	}
	return fmt.Sprintf("%.0f %s", value, unit)
}

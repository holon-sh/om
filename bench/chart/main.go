// Command chart reads the lines bench prints, one a run, and writes the README's chart of each server's median
// milliseconds a call, for light and dark pages. It prints the medians and ranges of every measure.
package main

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"slices"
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

	// The axis fits every server but one more than ten times slower than the next, whose bar is cut short.
	sorted := slices.Sorted(slices.Values(medians))
	longest := sorted[len(sorted)-1]
	if len(sorted) > 1 && longest > 10*sorted[len(sorted)-2] {
		longest = sorted[len(sorted)-2]
	}
	step := math.Pow(10, math.Floor(math.Log10(longest)))
	for _, finer := range []float64{step / 5, step / 2} {
		if longest/finer <= 5 {
			step = finer
			break
		}
	}
	end := math.Ceil(longest/step) * step

	for mode, t := range themes {
		var svg strings.Builder
		height := top + row*len(names) + 34
		fmt.Fprintf(&svg, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="%d" height="%d" role="img" font-family="-apple-system, BlinkMacSystemFont, 'Segoe UI', 'Noto Sans', Helvetica, Arial, sans-serif">`+"\n",
			width, height, width, height)
		for tick := 0.0; tick <= end+step/2; tick += step {
			x := left + tick/end*plot
			fmt.Fprintf(&svg, `<line x1="%.1f" y1="%d" x2="%.1f" y2="%d" stroke="%s"/>`+"\n", x, top-4, x, top+row*len(names), t.grid)
			label := "0"
			if tick > 0 {
				label = fmt.Sprintf("%g ms", tick)
			}
			fmt.Fprintf(&svg, `<text x="%.1f" y="%d" font-size="12" fill="%s" text-anchor="middle">%s</text>`+"\n", x, top+row*len(names)+18, t.muted, label)
		}
		for i, name := range names {
			y, fill, weight := float64(top+row*i+(row-bar)/2), t.others, 400
			if i == 0 {
				fill, weight = t.om, 600
			}
			length := max(medians[i]/end*plot, 2)
			radius := min(4, length/2)
			if medians[i] > end {
				// Cut short: the bar runs past the axis, with a hatched break in it.
				length = plot + 30
				fmt.Fprintf(&svg, `<rect x="%d" y="%.0f" width="%d" height="%d" fill="%s"/>`+"\n", left, y, plot+8, bar, fill)
				for _, x := range []int{left + plot + 9, left + plot + 13} {
					fmt.Fprintf(&svg, `<path d="M%d %.0fl4 -%d" stroke="%s" stroke-width="1.5"/>`+"\n", x, y+bar, bar, fill)
				}
				fmt.Fprintf(&svg, `<path d="M%d %.0fh%.0fa4 4 0 0 1 4 4v%da4 4 0 0 1 -4 4h-%.0fz" fill="%s"/>`+"\n", left+plot+18, y, length-plot-22, bar-8, length-plot-22, fill)
			} else {
				fmt.Fprintf(&svg, `<path d="M%d %.0fh%.1fa%.1f %.1f 0 0 1 %.1f %.1fv%.1fa%.1f %.1f 0 0 1 -%.1f %.1fh-%.1fz" fill="%s"/>`+"\n",
					left, y, length-radius, radius, radius, radius, radius, bar-2*radius, radius, radius, radius, radius, length-radius, fill)
			}
			fmt.Fprintf(&svg, `<text x="%d" y="%.1f" font-size="14" font-weight="%d" fill="%s" text-anchor="end">%s</text>`+"\n", left-12, y+bar/2+4.5, weight, t.ink, name)
			// The page's colour around the figure keeps a grid line from running through it.
			fmt.Fprintf(&svg, `<text x="%.1f" y="%.1f" font-size="13" font-weight="%d" fill="%s" stroke="%s" stroke-width="4" paint-order="stroke">%s</text>`+"\n",
				left+length+8, y+bar/2+4.5, weight, t.ink, t.page, written(medians[i]))
		}
		svg.WriteString("</svg>\n")
		if err := os.WriteFile(".github/benchmark-"+mode+".svg", []byte(svg.String()), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "chart:", err)
			os.Exit(1)
		}
	}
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

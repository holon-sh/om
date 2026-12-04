// Command chart reads the lines bench prints, one a run, and writes the README's light and dark benchmark charts.
// It prints the medians and ranges of every measure.
//
// Bar charts draw as om.holon.tools draws them; Peak memory and CPU cores draw as row-by-row zoom-out unit grids
// (1 square = 128 MB and 1 square = 1 CPU core) forming one square with a synchronized side legend. Without animation,
// as when a reader prefers reduced motion (https://drafts.csswg.org/mediaqueries-5/#prefers-reduced-motion), every
// chart is shown whole.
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

type theme struct {
	page, ink, muted, grid, om, others string
	shades                             map[string][2]string // [fill, stroke] per repository
}

var themes = map[string]theme{
	"light": {
		page: "#ffffff", ink: "#1f2328", muted: "#59636e", grid: "#d1d9e0", om: "#2a78d6", others: "#818b98",
		shades: map[string][2]string{
			"matthewhand/mcp-openapi-proxy": {"#4e5968", "#39424e"},
			"holon-sh/om":                   {"#2a78d6", "#1f61b2"},
			"ivo-toby/mcp-openapi-server":   {"#8b98aa", "#707e92"},
			"awslabs/mcp":                   {"#b8c2d0", "#9aa6b8"},
			"PrefectHQ/fastmcp":             {"#cfd7e2", "#b2bccb"},
		},
	},
	"dark": {
		page: "#0d1117", ink: "#f0f6fc", muted: "#9198a1", grid: "#3d444d", om: "#3987e5", others: "#656c76",
		shades: map[string][2]string{
			"matthewhand/mcp-openapi-proxy": {"#95a0ad", "#b4bec9"},
			"holon-sh/om":                   {"#3987e5", "#5ca0f0"},
			"ivo-toby/mcp-openapi-server":   {"#697380", "#828d9b"},
			"awslabs/mcp":                   {"#48515d", "#606a78"},
			"PrefectHQ/fastmcp":             {"#303740", "#464f5b"},
		},
	},
}

const (
	pause = 0.2  // seconds the break takes to appear
	whole = 30.0 // seconds by which a bar past the cut is drawn
	fps   = 30.0 // the most often a figure changes
)

type entry struct {
	name  string
	value float64
}

type chartSpec struct {
	file    string
	rows    []entry
	cut     float64 // 0 means scale to the longest bar
	pace    float64 // seconds per unit; 0 means 2.5s for the full scale
	stacked bool    // place each server name above its bar for half-width two-column charts
	static  bool    // draw bars and figures whole without animation
	right   int     // optional right label margin override
	format  func(float64) string
}

type gridEntry struct {
	name  string
	label string
	cells int
	frac  float64 // when >0 and cells==1, draw a partially filled single unit square
	delay float64
}

type gridSpec struct {
	file     string
	gridN    int
	pitch    float64
	cell     float64
	duration float64
	camKeyfr string
	entries  []gridEntry
}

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
	medians := make([][4]float64, len(names))
	for i, name := range names {
		fmt.Printf("%-30s", name)
		for j, unit := range []string{"ms", "calls/s", "calls/CPU-s", "MB"} {
			measured := slices.Sorted(slices.Values(runs[name][j]))
			figure := "%.0f"
			if j == 0 {
				figure = "%.3f"
			}
			fmt.Printf("  "+figure+" %s ("+figure+" to "+figure+")", measured[len(measured)/2], unit, measured[0], measured[len(measured)-1])
			medians[i][j] = measured[len(measured)/2]
		}
		fmt.Printf("  %d runs\n", len(runs[name][0]))
	}

	makeRows := func(col int, desc bool) []entry {
		rows := make([]entry, len(names))
		for i, name := range names {
			rows[i] = entry{name, medians[i][col]}
		}
		slices.SortStableFunc(rows, func(a, b entry) int {
			if desc {
				if a.value > b.value {
					return -1
				}
				if a.value < b.value {
					return 1
				}
				return 0
			}
			if a.value < b.value {
				return -1
			}
			if a.value > b.value {
				return 1
			}
			return 0
		})
		return rows
	}

	barCharts := []chartSpec{
		{file: "benchmark", rows: makeRows(0, false), cut: 5.0, pace: 1.0, format: formatTime},
		{file: "benchmark-concurrency", rows: makeRows(1, true), stacked: true, static: true, format: formatRate},
		{file: "benchmark-cpu-bars", rows: makeRows(2, true), stacked: true, right: 156, format: formatCPU},
		{file: "benchmark-memory-bars", rows: makeRows(3, false), cut: 1024, stacked: true, format: formatMemory},
		{
			file:    "benchmark-context",
			cut:     1e6,
			stacked: true,
			static:  true,
			rows: []entry{
				{"holon-sh/om", 291},
				{"matthewhand/mcp-openapi-proxy", 90_942},
				{"ivo-toby/mcp-openapi-server", 462_780},
				{"PrefectHQ/fastmcp", 87_474_981},
				{"awslabs/mcp", 87_897_615},
			},
			format: formatTokens,
		},
		{
			file:    "benchmark-startup",
			cut:     2_000,
			stacked: true,
			rows: []entry{
				{"ivo-toby/mcp-openapi-server", 199},
				{"holon-sh/om", 673},
				{"matthewhand/mcp-openapi-proxy", 686},
				{"PrefectHQ/fastmcp", 27_800},
				{"awslabs/mcp", 37_500},
			},
			format: formatTime,
		},
	}

	for _, c := range barCharts {
		if len(c.rows) == 0 {
			continue
		}
		writeBarChart(c)
	}

	if memRows := makeRows(3, false); len(memRows) > 0 {
		delays := []float64{0.20, 0.95, 3.10, 5.40, 6.30}
		var entries []gridEntry
		total := 0
		for i, r := range memRows {
			blocks := r.value / 128.0
			full := int(math.Floor(blocks))
			frac := blocks - float64(full)
			cells := full
			if frac > 0.01 {
				cells++
			} else {
				frac = 0
			}
			total += cells
			d := 6.30
			if i < len(delays) {
				d = delays[i]
			}
			entries = append(entries, gridEntry{name: r.name, label: formatMemory(r.value), cells: cells, frac: frac, delay: d})
		}
		gridN := int(math.Ceil(math.Sqrt(float64(total))))
		writeGridChart(gridSpec{
			file:     "benchmark-memory",
			gridN:    gridN,
			pitch:    20.0,
			cell:     15.5,
			duration: 8.5,
			camKeyfr: "0%,24%{transform:scale(3.0)}40%,60%{transform:scale(1.7)}78%,100%{transform:scale(1)}",
			entries:  entries,
		})
	}

	if cpuRows := makeRows(2, true); len(cpuRows) > 0 {
		delays := []float64{0.20, 1.00, 3.40, 4.20, 6.40}
		var entries []gridEntry
		total := 0
		for i, r := range cpuRows {
			cores := 10_000.0 / r.value
			cells := int(math.Round(cores))
			var frac float64
			if cores < 1 {
				cells, frac = 1, cores
			}
			total += cells
			d := 6.40
			if i < len(delays) {
				d = delays[i]
			}
			entries = append(entries, gridEntry{name: r.name, label: formatCores(cores), cells: cells, frac: frac, delay: d})
		}
		gridN := int(math.Ceil(math.Sqrt(float64(total))))
		writeGridChart(gridSpec{
			file:     "benchmark-cpu",
			gridN:    gridN,
			pitch:    3.0,
			cell:     2.2,
			duration: 9.0,
			camKeyfr: "0%,24%{transform:scale(16)}42%,62%{transform:scale(3.4)}80%,100%{transform:scale(1)}",
			entries:  entries,
		})
	}
}

func writeGridChart(g gridSpec) {
	pad := 4.0
	inner := pad*2 + float64(g.gridN)*g.pitch
	boxDisp := 200.0
	legendX := boxDisp + 16
	svgW := 512
	svgH := 208

	for mode, t := range themes {
		var svg strings.Builder
		fmt.Fprintf(&svg, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="%d" height="%d" role="img" font-family="-apple-system, BlinkMacSystemFont, 'Segoe UI', 'Noto Sans', Helvetica, Arial, sans-serif">`+"\n",
			svgW, svgH, svgW, svgH)
		fmt.Fprintf(&svg, `<style>@keyframes cam{%s}@keyframes pop{from{opacity:0}to{opacity:1}}@keyframes leg{from{opacity:0;transform:translateX(4px)}to{opacity:1;transform:translateX(0)}}.cam{transform-origin:%.0fpx %.0fpx;animation:cam %ss cubic-bezier(0.32,0.72,0,1) forwards}.pop{opacity:0;animation:pop 0.55s ease-out forwards}.leg{opacity:0;animation:leg 0.45s ease-out forwards}@media (prefers-reduced-motion:reduce){.cam,.pop,.leg{animation:none!important;opacity:1!important;transform:none!important}}</style>`+"\n",
			g.camKeyfr, pad, pad, seconds(g.duration))

		// Nested SVG clips the zoomed-in camera strictly inside the square frame
		fmt.Fprintf(&svg, `<svg x="4" y="4" width="%.0f" height="%.0f" viewBox="0 0 %.1f %.1f" overflow="hidden">`+"\n", boxDisp, boxDisp, inner, inner)
		svg.WriteString("<defs>\n")
		rx := "0.2"
		fracStroke := "0.25"
		if g.cell >= 10 {
			rx = fmt.Sprintf("%.2f", g.cell*0.14)
			fracStroke = fmt.Sprintf("%.2f", g.cell*0.06)
		} else if g.cell > 2.5 {
			rx = "0.5"
		}
		for idx, e := range g.entries {
			shade := shadeOf(t, e.name)
			fmt.Fprintf(&svg, `<pattern id="p%d" x="%.0f" y="%.0f" width="%.2f" height="%.2f" patternUnits="userSpaceOnUse"><rect x="0" y="0" width="%.2f" height="%.2f" rx="%s" fill="%s"/></pattern>`+"\n",
				idx, pad, pad, g.pitch, g.pitch, g.cell, g.cell, rx, shade[0])
		}
		cursor := 0
		for idx, e := range g.entries {
			full := e.cells
			if e.frac > 0 {
				full--
			}
			if full > 0 {
				fmt.Fprintf(&svg, `<clipPath id="c%d">%s</clipPath>`+"\n", idx, rowRects(cursor, cursor+full, g.gridN, pad, g.pitch))
			}
			if e.frac > 0 {
				pos := cursor + full
				r, c := pos/g.gridN, pos%g.gridN
				x := pad + float64(c)*g.pitch
				y := pad + float64(r)*g.pitch
				fmt.Fprintf(&svg, `<clipPath id="fc%d"><rect x="%.2f" y="%.2f" width="%.2f" height="%.2f" rx="%s"/></clipPath>`+"\n", idx, x, y, g.cell, g.cell, rx)
			}
			cursor += e.cells
		}
		svg.WriteString("</defs>\n")

		svg.WriteString(`<g class="cam">` + "\n")
		cursor = 0
		span := float64(g.gridN) * g.pitch
		for idx, e := range g.entries {
			full := e.cells
			if e.frac > 0 {
				full--
			}
			shade := shadeOf(t, e.name)
			fmt.Fprintf(&svg, `<g class="pop" style="animation-delay:%ss">`, seconds(e.delay))
			if full > 0 {
				fmt.Fprintf(&svg, `<rect x="%.0f" y="%.0f" width="%.2f" height="%.2f" fill="url(#p%d)" clip-path="url(#c%d)"/>`, pad, pad, span, span, idx, idx)
			}
			if e.frac > 0 {
				pos := cursor + full
				r, c := pos/g.gridN, pos%g.gridN
				x := pad + float64(c)*g.pitch
				y := pad + float64(r)*g.pitch
				fw := max(0.8, e.frac*g.cell)
				fmt.Fprintf(&svg, `<rect x="%.2f" y="%.2f" width="%.2f" height="%.2f" fill="%s" clip-path="url(#fc%d)"/><rect x="%.2f" y="%.2f" width="%.2f" height="%.2f" rx="%s" fill="none" stroke="%s" stroke-width="%s" opacity="0.65"/>`,
					x, y, fw, g.cell, shade[0], idx, x, y, g.cell, g.cell, rx, shade[1], fracStroke)
			}
			svg.WriteString("</g>\n")
			cursor += e.cells
		}
		svg.WriteString("</g>\n</svg>\n")

		// Synchronized side legend (compact, values right beside full repo names)
		legTop := 42.0
		legStep := 30.0
		valX := float64(svgW - 6)
		for i, e := range g.entries {
			shade := shadeOf(t, e.name)
			ours := strings.HasPrefix(e.name, "holon-sh/om")
			nameFill, valFill, weight := t.muted, t.muted, 400
			if ours {
				nameFill, valFill, weight = t.ink, t.om, 600
			}
			y := legTop + float64(i)*legStep
			fmt.Fprintf(&svg, `<g class="leg" style="animation-delay:%ss">`, seconds(e.delay))
			fmt.Fprintf(&svg, `<rect x="%.0f" y="%.1f" width="12" height="12" rx="2.5" fill="%s" stroke="%s" stroke-width="1"/>`, legendX, y-10, shade[0], shade[1])
			fmt.Fprintf(&svg, `<text x="%.0f" y="%.1f" font-size="12" font-weight="%d" fill="%s">%s</text>`, legendX+18, y, weight, nameFill, e.name)
			fmt.Fprintf(&svg, `<text x="%.0f" y="%.1f" font-size="12" font-weight="%d" fill="%s" text-anchor="end" font-family="ui-monospace, SFMono-Regular, Menlo, monospace">%s</text>`, valX, y, weight, valFill, e.label)
			svg.WriteString("</g>\n")
		}

		svg.WriteString("</svg>\n")
		if err := os.WriteFile(".github/"+g.file+"-"+mode+".svg", []byte(svg.String()), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "chart:", err)
			os.Exit(1)
		}
	}
}

func shadeOf(t theme, name string) [2]string {
	if s, ok := t.shades[name]; ok {
		return s
	}
	return [2]string{t.others, t.grid}
}

func rowRects(start, end, cols int, pad, pitch float64) string {
	if end <= start {
		return ""
	}
	var out strings.Builder
	add := func(c0, r0, cw, rh int) {
		fmt.Fprintf(&out, `<rect x="%.2f" y="%.2f" width="%.2f" height="%.2f"/>`,
			pad+float64(c0)*pitch, pad+float64(r0)*pitch, float64(cw)*pitch, float64(rh)*pitch)
	}
	rStart, cStart := start/cols, start%cols
	rEnd, cEnd := (end-1)/cols, (end-1)%cols
	if rStart == rEnd {
		add(cStart, rStart, cEnd-cStart+1, 1)
		return out.String()
	}
	midStart := rStart
	if cStart > 0 {
		add(cStart, rStart, cols-cStart, 1)
		midStart = rStart + 1
	}
	midEnd := rEnd
	if cEnd == cols-1 {
		midEnd = rEnd + 1
	}
	if midEnd > midStart {
		add(0, midStart, cols, midEnd-midStart)
	}
	if midEnd == rEnd {
		add(0, rEnd, cEnd+1, 1)
	}
	return out.String()
}

func writeBarChart(c chartSpec) {
	width, left, right := 760, 232, 128
	top, rowH, barH := 12, 38, 20
	if c.stacked {
		width, left, right = 420, 4, 128
		top, rowH, barH = 10, 48, 18
	}
	if c.right > 0 {
		right = c.right
	}
	plot := width - left - right

	scale := c.cut
	if scale == 0 {
		for _, r := range c.rows {
			scale = max(scale, r.value)
		}
	}
	pace := c.pace
	if pace == 0 {
		pace = 2.5 / scale
	}

	for mode, t := range themes {
		var svg strings.Builder
		height := top + rowH*len(c.rows) + 8
		fmt.Fprintf(&svg, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="%d" height="%d" role="img" font-family="-apple-system, BlinkMacSystemFont, 'Segoe UI', 'Noto Sans', Helvetica, Arial, sans-serif">`+"\n",
			width, height, width, height)
		if !c.static {
			svg.WriteString(`<style>.f{opacity:0}@keyframes on{from,to{opacity:1}}@keyframes off{from,to{opacity:0}}` +
				`@keyframes grow{from{clip-path:inset(0 100% 0 0)}to{clip-path:inset(0)}}@media (prefers-reduced-motion:reduce){*{animation:none!important}}</style>` + "\n")
		}
		if !c.stacked {
			fmt.Fprintf(&svg, `<line x1="%d" y1="%d" x2="%d" y2="%d" stroke="%s"/>`+"\n", left, top-4, left, top+rowH*len(c.rows)+4, t.grid)
		}

		for i, item := range c.rows {
			fill, weight := t.others, 400
			if strings.HasPrefix(item.name, "holon-sh/om") {
				fill, weight = t.om, 600
			}
			var y float64
			if c.stacked {
				labelY := float64(top + rowH*i + 14)
				y = float64(top + rowH*i + 22)
				fmt.Fprintf(&svg, `<text x="%d" y="%.1f" font-size="13" font-weight="%d" fill="%s">%s</text>`+"\n", left, labelY, weight, t.ink, item.name)
				fmt.Fprintf(&svg, `<line x1="%d" y1="%.0f" x2="%d" y2="%.0f" stroke="%s"/>`+"\n", left, y-2, left, y+float64(barH)+2, t.grid)
			} else {
				y = float64(top + rowH*i + (rowH-barH)/2)
				fmt.Fprintf(&svg, `<text x="%d" y="%.1f" font-size="14" font-weight="%d" fill="%s" text-anchor="end">%s</text>`+"\n", left-12, y+float64(barH)/2+4.5, weight, t.ink, item.name)
			}

			value := item.value
			drawn := min(value, scale)
			drawnDur := drawn * pace
			length := max(drawn/scale*float64(plot), 2)
			radius := min(4, length/2)
			if c.static {
				if value > scale {
					length = float64(plot) + 30
					fmt.Fprintf(&svg, `<rect x="%d" y="%.0f" width="%d" height="%d" fill="%s"/>`+"\n", left, y, plot+8, barH, fill)
					for _, x := range []int{left + plot + 9, left + plot + 13} {
						fmt.Fprintf(&svg, `<path d="M%d %.0fl4 -%d" stroke="%s" stroke-width="1.5"/>`+"\n", x, y+float64(barH), barH, fill)
					}
					fmt.Fprintf(&svg, `<path d="M%d %.0fh%.0fa4 4 0 0 1 4 4v%da4 4 0 0 1 -4 4h-%.0fz" fill="%s"/>`+"\n",
						left+plot+18, y, length-float64(plot)-22, barH-8, length-float64(plot)-22, fill)
				} else {
					fmt.Fprintf(&svg, `<path d="M%d %.0fh%.1fa%.1f %.1f 0 0 1 %.1f %.1fv%.1fa%.1f %.1f 0 0 1 -%.1f %.1fh-%.1fz" fill="%s"/>`+"\n",
						left, y, length-radius, radius, radius, radius, radius, float64(barH)-2*radius, radius, radius, radius, radius, length-radius, fill)
				}
				fmt.Fprintf(&svg, `<text x="%.1f" y="%.1f" font-size="13" font-weight="%d" fill="%s">%s</text>`+"\n",
					float64(left)+length+8, y+float64(barH)/2+4.5, weight, t.ink, c.format(value))
				continue
			}

			moves := []move{{0, -length}, {drawnDur, 0}}
			end := drawnDur
			if value > scale {
				end = whole
				rest := end - drawnDur - pause
				length = float64(plot) + 30
				moves = []move{{0, -length}, {drawnDur, -22}, {drawnDur + pause, -12}, {end, 0}}
				fmt.Fprintf(&svg, `<rect x="%d" y="%.0f" width="%d" height="%d" fill="%s" style="animation:grow %ss linear"/>`+"\n", left, y, plot+8, barH, fill, seconds(drawnDur))
				for _, x := range []int{left + plot + 9, left + plot + 13} {
					fmt.Fprintf(&svg, `<path d="M%d %.0fl4 -%d" stroke="%s" stroke-width="1.5" style="animation:off %ss"/>`+"\n", x, y+float64(barH), barH, fill, seconds(drawnDur))
				}
				fmt.Fprintf(&svg, `<path d="M%d %.0fh%.0fa4 4 0 0 1 4 4v%da4 4 0 0 1 -4 4h-%.0fz" fill="%s" style="animation:grow %ss linear %ss backwards"/>`+"\n",
					left+plot+18, y, length-float64(plot)-22, barH-8, length-float64(plot)-22, fill, seconds(rest), seconds(drawnDur+pause))
			} else {
				fmt.Fprintf(&svg, `<path d="M%d %.0fh%.1fa%.1f %.1f 0 0 1 %.1f %.1fv%.1fa%.1f %.1f 0 0 1 -%.1f %.1fh-%.1fz" fill="%s" style="animation:grow %ss linear"/>`+"\n",
					left, y, length-radius, radius, radius, radius, radius, float64(barH)-2*radius, radius, radius, radius, radius, length-radius, fill, seconds(drawnDur))
			}

			fmt.Fprintf(&svg, `<style>@keyframes m%d{`, i)
			for _, m := range moves {
				pct := 0.0
				if end > 0 {
					pct = m.at / end * 100
				}
				fmt.Fprintf(&svg, `%.2f%%{transform:translateX(%.1fpx)}`, pct, m.offset)
			}
			svg.WriteString("}</style>\n")
			fmt.Fprintf(&svg, `<g transform="translate(%.1f %.1f)" font-size="13" font-weight="%d" fill="%s" stroke="%s" stroke-width="4" paint-order="stroke"><g style="animation:m%d %ss linear">`+"\n",
				float64(left)+length+8, y+float64(barH)/2+4.5, weight, t.ink, t.page, i, seconds(end))
			counts := figures(drawn, drawnDur, value, end, c.format)
			for n, f := range counts {
				next := end
				if n+1 < len(counts) {
					next = counts[n+1].at
				}
				fmt.Fprintf(&svg, `<text class="f" style="animation:on %ss %ss">%s</text>`+"\n", seconds(next-f.at), seconds(f.at), f.text)
			}
			fmt.Fprintf(&svg, `<text style="animation:off %ss">%s</text>`+"\n", seconds(end), c.format(value))
			svg.WriteString("</g></g>\n")
		}
		svg.WriteString("</svg>\n")
		if err := os.WriteFile(".github/"+c.file+"-"+mode+".svg", []byte(svg.String()), 0o644); err != nil {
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

func figures(drawn, drawnDur, value, end float64, format func(float64) string) []figure {
	var all []figure
	step := 1 / fps
	for at := 0.0; at < end; at += step {
		var cur float64
		switch {
		case at <= drawnDur && drawnDur > 0:
			cur = at / drawnDur * drawn
		case at <= drawnDur+pause:
			cur = drawn
		default:
			cur = drawn + (at-drawnDur-pause)/(end-drawnDur-pause)*(value-drawn)
		}
		text := format(cur)
		if len(all) > 0 && all[len(all)-1].text == text {
			continue
		}
		all = append(all, figure{at, text})
	}
	return all
}

func seconds(s float64) string {
	return strconv.FormatFloat(math.Round(s*1000)/1000, 'f', -1, 64)
}

func commas(n int64) string {
	s := strconv.FormatInt(n, 10)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
	}
	for i := rem; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func sig(value float64) string {
	switch {
	case value < 10:
		return fmt.Sprintf("%.2f", value)
	case value < 100:
		return fmt.Sprintf("%.1f", value)
	}
	return commas(int64(math.Round(value)))
}

func formatTime(ms float64) string {
	switch {
	case ms < 1:
		return sig(ms*1000) + " µs"
	case ms < 1000:
		return sig(ms) + " ms"
	}
	return sig(ms/1000) + " s"
}

func formatRate(v float64) string {
	return commas(int64(math.Round(v))) + "/s"
}

func formatCPU(v float64) string {
	return commas(int64(math.Round(v))) + " calls/CPU-sec"
}

func formatCores(v float64) string {
	switch {
	case v < 1:
		return fmt.Sprintf("%.2f cores", v)
	case v < 10:
		return fmt.Sprintf("%.1f cores", v)
	}
	return commas(int64(math.Round(v))) + " cores"
}

func formatMemory(mb float64) string {
	if mb < 1024 {
		return commas(int64(math.Round(mb))) + " MB"
	}
	return sig(mb/1024) + " GB"
}

func formatTokens(v float64) string {
	switch {
	case v < 1e3:
		return commas(int64(math.Round(v))) + " tokens"
	case v < 1e6:
		return sig(v/1e3) + "k tokens"
	}
	return sig(v/1e6) + "M tokens"
}

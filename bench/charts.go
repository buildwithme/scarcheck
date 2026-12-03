package main

import (
	"fmt"
	"math"
	"strings"
)

// theme holds the site palette (web/src styles): ink, paper, amber and the ink greys.
type theme struct {
	suffix                            string
	bg, text, muted, grid, axis       string
	caught, missed, alarm, onMissed   string
	p50, p95, budget, onAccent, frame string
}

var light = theme{
	suffix: "", bg: "#FBFAF6", text: "#0C0B09", muted: "#6B665D", grid: "#E4E0D6", axis: "#B5AFA3",
	caught: "#FFB224", missed: "#D9D4C9", alarm: "#C2362F", onMissed: "#34312A",
	p50: "#FFB224", p95: "#9A5B00", budget: "#8F897E", onAccent: "#0C0B09", frame: "#E4E0D6",
}

var dark = theme{
	suffix: "-dark", bg: "#0C0B09", text: "#FBFAF6", muted: "#8F897E", grid: "#22201B", axis: "#45413A",
	caught: "#FFB224", missed: "#45413A", alarm: "#FF6B65", onMissed: "#ECE8DF",
	p50: "#FFB224", p95: "#FFDB8A", budget: "#6B665D", onAccent: "#0C0B09", frame: "#2A2822",
}

const (
	sans = `Geist, ui-sans-serif, system-ui, -apple-system, 'Segoe UI', Roboto, Helvetica, Arial, sans-serif`
	mono = `'Geist Mono', ui-monospace, SFMono-Regular, Menlo, Consolas, monospace`
)

var xmlEsc = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")

type svg struct{ b strings.Builder }

func (s *svg) f(format string, a ...any) { fmt.Fprintf(&s.b, format+"\n", a...) }

func (s *svg) text(x, y, size float64, fill, anchor, weight, family, body string) {
	s.f(`<text x="%.1f" y="%.1f" font-size="%g" fill="%s" text-anchor="%s" font-weight="%s" font-family="%s">%s</text>`,
		x, y, size, fill, anchor, weight, family, xmlEsc.Replace(body))
}

func (s *svg) open(w, h int, t theme, title, desc string) {
	s.f(`<?xml version="1.0" encoding="UTF-8"?>`)
	s.f(`<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d" role="img" aria-labelledby="title desc">`, w, h, w, h)
	s.f(`<title id="title">%s</title>`, xmlEsc.Replace(title))
	s.f(`<desc id="desc">%s</desc>`, xmlEsc.Replace(desc))
	s.f(`<rect width="%d" height="%d" rx="12" fill="%s" stroke="%s"/>`, w, h, t.bg, t.frame)
}

func (s *svg) close() string {
	s.f(`</svg>`)
	return s.b.String()
}

func machineLine(r report) string {
	m := r.Machine
	return fmt.Sprintf("%s · %s %s · %s · %d CPUs · load %s", r.Scar, m.OS, m.Arch, orDash(m.CPU), m.CPUs, m.Load)
}

// catchChart is one stacked bar per group: caught and missed of the repeats and variants, then
// the clean changes, where a filled slot is a false alarm.
func catchChart(r report, t theme) string {
	const w, left, right, top, rowH, barH = 800, 150, 210, 120, 44, 24
	per := 0
	for _, g := range r.Groups {
		per = max(per, g.Cases)
	}
	units := 3 * per
	h := top + rowH*len(r.Groups) + 104
	plotW := float64(w - left - right)
	unit := plotW / float64(units)
	x := func(u int) float64 { return left + float64(u)*unit }

	s := r.Summary
	var c svg
	desc := fmt.Sprintf("Repeats caught %d of %d, variants caught %d of %d, false alarms %d of %d clean changes.",
		s.RepeatCaught, s.Cases, s.VariantCaught, s.Cases, s.CleanFlagged, s.Cases)
	c.open(w, h, t, "Mistakes caught at commit, by group", desc)
	c.text(32, 44, 22, t.text, "start", "650", sans, "Mistakes caught at commit, by group")
	c.text(32, 68, 14, t.muted, "start", "400", sans,
		fmt.Sprintf("%d cases · scar check --staged after each patch · repeats %d/%d, variants %d/%d, false alarms %d/%d",
			s.Cases, s.RepeatCaught, s.Cases, s.VariantCaught, s.Cases, s.CleanFlagged, s.Cases))

	lx := 32.0
	for _, l := range []struct{ fill, stroke, name string }{
		{t.caught, t.caught, "Caught"}, {t.missed, t.missed, "Missed"},
		{t.alarm, t.alarm, "False alarm"}, {"none", t.axis, "Clean change, not flagged"},
	} {
		dash := ""
		if l.fill == "none" {
			dash = ` stroke-dasharray="3 3"`
		}
		c.f(`<rect x="%.1f" y="86" width="14" height="14" rx="3" fill="%s" stroke="%s"%s/>`, lx, l.fill, l.stroke, dash)
		c.text(lx+20, 98, 13, t.text, "start", "400", sans, l.name)
		lx += 20 + float64(len(l.name))*7.4 + 22
	}

	plotTop, plotBottom := float64(top), float64(top+rowH*len(r.Groups))
	for u := 0; u <= units; u += 2 {
		c.f(`<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s"/>`, x(u), plotTop-6, x(u), plotBottom, t.grid)
		c.text(x(u), plotBottom+20, 12, t.muted, "middle", "400", mono, fmt.Sprint(u))
	}
	split := x(2 * per)
	c.f(`<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1.5"/>`, split, plotTop-6, split, plotBottom, t.axis)
	c.text((left+split)/2, plotBottom+40, 12, t.muted, "middle", "400", sans, fmt.Sprintf("%d repeats + %d variants: should be caught", per, per))
	c.text((split+x(units))/2, plotBottom+40, 12, t.muted, "middle", "400", sans, fmt.Sprintf("%d clean: should pass", per))

	for i, g := range r.Groups {
		y := plotTop + float64(i*rowH) + (rowH-barH)/2
		mid := y + barH/2 + 4.5
		c.text(left-14, mid, 14, t.text, "end", "500", sans, g.Label)
		caught := g.RepeatCaught + g.VariantCaught
		seg := func(from, n int, fill, ink string) {
			if n == 0 {
				return
			}
			c.f(`<rect x="%.1f" y="%.1f" width="%.1f" height="%d" rx="4" fill="%s"/>`, x(from)+1, y, float64(n)*unit-2, barH, fill)
			c.text(x(from)+float64(n)*unit/2, mid, 12, ink, "middle", "600", mono, fmt.Sprint(n))
		}
		seg(0, caught, t.caught, t.onAccent)
		seg(caught, g.Missed, t.missed, t.onMissed)
		quiet := g.Cases - g.FalseAlarms
		if quiet > 0 {
			c.f(`<rect x="%.1f" y="%.1f" width="%.1f" height="%d" rx="4" fill="none" stroke="%s" stroke-dasharray="3 3"/>`,
				x(2*per+g.FalseAlarms)+1, y+0.5, float64(quiet)*unit-2, barH-1, t.axis)
		}
		seg(2*per, g.FalseAlarms, t.alarm, "#FFFFFF")
		c.text(float64(w-right)+16, mid, 13, t.text, "start", "500", sans,
			fmt.Sprintf("%d/%d caught · %d false alarm%s", caught, 2*g.Cases, g.FalseAlarms, word(g.FalseAlarms == 1, "", "s")))
	}

	c.text(32, float64(h)-34, 12.5, t.text, "start", "500", sans,
		"Rule only in CLAUDE.md: 0 caught in every group. It is advice for the agent, not a check.")
	c.text(32, float64(h)-15, 11, t.muted, "start", "400", sans, machineLine(r))
	return c.close()
}

// latencyChart is the PreToolUse hook's p50 and p95 against the number of lessons, on a log x axis.
func latencyChart(r report, t theme) string {
	const w, h, left, right, top, bottom = 800, 476, 84, 48, 124, 128
	pts := r.Speed.Hook
	const budget = 50.0 // PreToolUse p95 budget, design/cli/cli.md "Latency and failure"
	peak := budget
	for _, p := range pts {
		peak = max(peak, p.P95)
	}
	step := niceStep(peak * 1.15 / 5)
	ymax := math.Ceil(peak*1.15/step) * step
	plotW, plotH := float64(w-left-right), float64(h-top-bottom)
	lo, hi := math.Log10(float64(pts[0].Lessons)), math.Log10(float64(pts[len(pts)-1].Lessons))
	pad := (hi - lo) * 0.08
	x := func(n int) float64 { return left + (math.Log10(float64(n))-lo+pad)/(hi-lo+2*pad)*plotW }
	y := func(ms float64) float64 { return float64(top) + plotH - ms/ymax*plotH }

	var c svg
	var parts []string
	for _, p := range pts {
		parts = append(parts, fmt.Sprintf("%d lessons: p50 %.1f ms, p95 %.1f ms", p.Lessons, p.P50, p.P95))
	}
	c.open(w, h, t, "scar hook PreToolUse latency", strings.Join(parts, "; ")+".")
	c.text(32, 44, 22, t.text, "start", "650", sans, "Agent hook latency vs lessons in the repo")
	c.text(32, 68, 14, t.muted, "start", "400", sans,
		fmt.Sprintf("scar hook claude-code pre-tool-use on a Bash call · %d runs per point · whole process, start to exit", pts[0].Runs))

	lx := 32.0
	for _, l := range []struct{ color, dash, name string }{{t.p50, "", "p50 (median)"}, {t.p95, "6 4", "p95"}} {
		c.f(`<line x1="%.1f" y1="94" x2="%.1f" y2="94" stroke="%s" stroke-width="3" stroke-dasharray="%s" stroke-linecap="round"/>`, lx, lx+26, l.color, l.dash)
		c.text(lx+34, 98.5, 13, t.text, "start", "400", sans, l.name)
		lx += 34 + float64(len(l.name))*7.4 + 26
	}

	for v := 0.0; v <= ymax+step/2; v += step {
		c.f(`<line x1="%d" y1="%.1f" x2="%d" y2="%.1f" stroke="%s"/>`, left, y(v), w-right, y(v), t.grid)
		c.text(left-10, y(v)+4, 12, t.muted, "end", "400", mono, fmt.Sprintf("%g", v))
	}
	c.f(`<line x1="%d" y1="%.1f" x2="%d" y2="%.1f" stroke="%s" stroke-width="1.5" stroke-dasharray="2 4"/>`, left, y(budget), w-right, y(budget), t.budget)
	c.text(left+8, y(budget)-7, 12, t.muted, "start", "400", sans, "PreToolUse budget, p95: 50 ms")
	c.f(`<line x1="%d" y1="%.1f" x2="%d" y2="%.1f" stroke="%s" stroke-width="1.5"/>`, left, y(0), w-right, y(0), t.axis)
	for _, p := range pts {
		c.text(x(p.Lessons), y(0)+22, 13, t.text, "middle", "600", mono, thousands(p.Lessons))
		c.text(x(p.Lessons), y(0)+40, 12, t.muted, "middle", "400", mono, fmt.Sprintf("p50 %.1f ms", p.P50))
		c.text(x(p.Lessons), y(0)+56, 12, t.muted, "middle", "400", mono, fmt.Sprintf("p95 %.1f ms", p.P95))
	}
	c.text(left+plotW/2, float64(h)-36, 13, t.muted, "middle", "400", sans, "lessons in .scarcheck/lessons (log scale)")
	c.f(`<text transform="translate(26 %.1f) rotate(-90)" font-size="13" fill="%s" text-anchor="middle" font-family="%s">ms per hook call</text>`, float64(top)+plotH/2, t.muted, sans)

	line := func(get func(timing) float64, color, dash string, above bool) {
		var d []string
		for _, p := range pts {
			d = append(d, fmt.Sprintf("%.1f,%.1f", x(p.Lessons), y(get(p))))
		}
		c.f(`<polyline points="%s" fill="none" stroke="%s" stroke-width="3" stroke-dasharray="%s" stroke-linejoin="round" stroke-linecap="round"/>`, strings.Join(d, " "), color, dash)
		for _, p := range pts {
			px, py := x(p.Lessons), y(get(p))
			c.f(`<circle cx="%.1f" cy="%.1f" r="5" fill="%s" stroke="%s" stroke-width="2"/>`, px, py, color, t.bg)
			if above {
				c.text(px, py-11, 12.5, t.text, "middle", "600", mono, fmt.Sprintf("%.1f ms", get(p)))
			}
		}
	}
	line(func(p timing) float64 { return p.P95 }, t.p95, "6 4", true)
	line(func(p timing) float64 { return p.P50 }, t.p50, "", false)

	c.text(32, float64(h)-15, 11, t.muted, "start", "400", sans, machineLine(r))
	return c.close()
}

// niceStep rounds raw up to 1, 2 or 5 times a power of ten.
func niceStep(raw float64) float64 {
	p := math.Pow(10, math.Floor(math.Log10(raw)))
	for _, m := range []float64{1, 2, 5, 10} {
		if m*p >= raw {
			return m * p
		}
	}
	return 10 * p
}

func thousands(n int) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

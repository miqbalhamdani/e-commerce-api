package product

import (
	"strings"
	"testing"
)

// PRD-T02 words the requirement as "strip script tags". Implemented literally
// that is a blacklist, and the corpus below is the argument for why the
// implementation is an allowlist instead: only the first two entries contain a
// <script> tag at all. A blacklist passes those two and fails every other one.

func TestSanitizeDescriptionDropsActiveContent(t *testing.T) {
	tests := []struct {
		name string
		in   string
	}{
		{"plain script tag", `<script>alert(1)</script>`},
		{"script with attributes", `<script type="text/javascript" src="//evil.test/x.js"></script>`},
		{"uppercase script", `<SCRIPT>alert(1)</SCRIPT>`},
		{"img onerror", `<img src=x onerror="alert(1)">`},
		{"svg onload", `<svg/onload=alert(1)>`},
		{"body onload", `<body onload=alert(1)>`},
		{"iframe", `<iframe src="//evil.test"></iframe>`},
		{"iframe srcdoc", `<iframe srcdoc="&lt;script&gt;alert(1)&lt;/script&gt;"></iframe>`},
		{"object", `<object data="//evil.test/x.swf"></object>`},
		{"embed", `<embed src="//evil.test/x">`},
		{"style with expression", `<style>body{background:url("javascript:alert(1)")}</style>`},
		{"inline style attribute", `<p style="background:url(javascript:alert(1))">x</p>`},
		{"javascript href", `<a href="javascript:alert(1)">click</a>`},
		{"JaVaScRiPt href", `<a href="JaVaScRiPt:alert(1)">click</a>`},
		{"data uri href", `<a href="data:text/html;base64,PHNjcmlwdD5hbGVydCgxKTwvc2NyaXB0Pg==">x</a>`},
		{"vbscript href", `<a href="vbscript:msgbox(1)">x</a>`},
		{"form and input", `<form action="//evil.test"><input name="pw" type="password"></form>`},
		{"meta refresh", `<meta http-equiv="refresh" content="0;url=//evil.test">`},
		{"base tag", `<base href="//evil.test/">`},
		{"link stylesheet", `<link rel="stylesheet" href="//evil.test/x.css">`},
		{"onmouseover on an allowed element", `<p onmouseover="alert(1)">hover</p>`},
		{"onfocus autofocus", `<p onfocus=alert(1) autofocus>x</p>`},
		{"mutation xss via malformed nesting", `<noscript><p title="</noscript><img src=x onerror=alert(1)>">`},
		{"template", `<template><script>alert(1)</script></template>`},
		{"math annotation", `<math><mtext><table><mglyph><style><img src=x onerror=alert(1)>`},
		{"null byte evasion", "<scr\x00ipt>alert(1)</scr\x00ipt>"},
		{"marquee onstart", `<marquee onstart=alert(1)>x</marquee>`},
		{"details ontoggle", `<details open ontoggle=alert(1)>x</details>`},
		{"video onerror", `<video><source onerror="alert(1)">`},
		{"audio onerror", `<audio src=x onerror=alert(1)>`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clean, ok := SanitizeDescription(tt.in)
			if !ok {
				t.Fatal("input was rejected for size, which is not what this case tests")
			}
			out := ""
			if clean != nil {
				out = *clean
			}
			lower := strings.ToLower(out)
			for _, banned := range []string{
				"<script", "<iframe", "<object", "<embed", "<style", "<form",
				"<input", "<meta", "<base", "<link", "<svg", "<math", "<template",
				"<marquee", "<video", "<audio", "<img",
				"javascript:", "vbscript:", "data:text/html",
				"onerror", "onload", "onmouseover", "onfocus", "ontoggle", "onstart",
				"srcdoc", "style=",
			} {
				if strings.Contains(lower, banned) {
					t.Fatalf("sanitized output still contains %q: %q", banned, out)
				}
			}
			if strings.Contains(out, "\x00") {
				t.Fatalf("sanitized output still contains a null byte: %q", out)
			}
		})
	}
}

func TestSanitizeDescriptionKeepsSafeRichText(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string // substrings that must survive
	}{
		{"paragraph", `<p>Soft cotton tee.</p>`, []string{"<p>", "Soft cotton tee."}},
		{"emphasis", `<p><strong>Bold</strong> and <em>italic</em></p>`, []string{"<strong>", "<em>"}},
		{"lists", `<ul><li>One</li><li>Two</li></ul>`, []string{"<ul>", "<li>", "One"}},
		{"ordered list", `<ol><li>First</li></ol>`, []string{"<ol>", "<li>"}},
		{"headings", `<h2>Spec</h2><h3>Fabric</h3>`, []string{"<h2>", "<h3>"}},
		{"blockquote and code", `<blockquote>q</blockquote><pre><code>x</code></pre>`, []string{"<blockquote>", "<code>"}},
		{"line break", `line<br>break`, []string{"<br"}},
		{"https link", `<a href="https://example.test/x">docs</a>`, []string{`href="https://example.test/x"`, "docs"}},
		{"mailto link", `<a href="mailto:a@example.test">mail</a>`, []string{"mailto:a@example.test"}},
		{"relative link", `<a href="/help">help</a>`, []string{`href="/help"`}},
		{"plain text passes through", `Just a description.`, []string{"Just a description."}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clean, ok := SanitizeDescription(tt.in)
			if !ok || clean == nil {
				t.Fatalf("safe input was dropped entirely: ok=%v clean=%v", ok, clean)
			}
			for _, want := range tt.want {
				if !strings.Contains(*clean, want) {
					t.Errorf("output %q lost %q", *clean, want)
				}
			}
		})
	}
}

// Outbound links get rel="nofollow noreferrer" so a product description can
// never be used to pass link equity or leak the referrer.
func TestSanitizeDescriptionHardensLinks(t *testing.T) {
	clean, ok := SanitizeDescription(`<a href="https://example.test/x">docs</a>`)
	if !ok || clean == nil {
		t.Fatal("link was dropped")
	}
	for _, want := range []string{"nofollow", "noreferrer"} {
		if !strings.Contains(*clean, want) {
			t.Errorf("output %q is missing rel=%s", *clean, want)
		}
	}
}

// "No description" must have exactly one representation, so markup that
// sanitizes down to nothing stores NULL, not "".
func TestSanitizeDescriptionCollapsesToNil(t *testing.T) {
	tests := []string{
		``,
		`   `,
		`<script>alert(1)</script>`,
		`<iframe src="//evil.test"></iframe>`,
		"\x00\x00",
	}
	for _, in := range tests {
		clean, ok := SanitizeDescription(in)
		if !ok {
			t.Fatalf("%q rejected for size", in)
		}
		if clean != nil {
			t.Errorf("SanitizeDescription(%q) = %q, want nil", in, *clean)
		}
	}
}

// The cap applies BEFORE the parser sees the input, so a megabyte of nested
// tags is refused rather than parsed.
func TestSanitizeDescriptionSizeCap(t *testing.T) {
	tests := []struct {
		name   string
		in     string
		wantOK bool
	}{
		{"exactly at the cap", strings.Repeat("a", MaxDescriptionBytes), true},
		{"one byte over", strings.Repeat("a", MaxDescriptionBytes+1), false},
		{"a megabyte of nesting", strings.Repeat("<div>", 200000), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, ok := SanitizeDescription(tt.in)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
		})
	}
}

// Sanitization must be idempotent: running the stored value through the policy
// again must not change it. If it were not, every PATCH round trip would
// slowly mangle the description.
func TestSanitizeDescriptionIsIdempotent(t *testing.T) {
	inputs := []string{
		`<p>Soft <strong>cotton</strong> tee.</p>`,
		`<a href="https://example.test/x">docs</a>`,
		`<ul><li>One</li></ul>`,
		`<p>quotes " and &amp; ampersands</p>`,
	}
	for _, in := range inputs {
		once, _ := SanitizeDescription(in)
		if once == nil {
			t.Fatalf("%q sanitized to nil", in)
		}
		twice, _ := SanitizeDescription(*once)
		if twice == nil || *twice != *once {
			t.Errorf("not idempotent for %q: %q then %v", in, *once, twice)
		}
	}
}

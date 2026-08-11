package category

import "testing"

func TestSlugify(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"simple", "T-Shirts", "t-shirts"},
		{"spaces collapse", "Men   and   Women", "men-and-women"},
		{"punctuation becomes one dash", "Men's // Shirts!!", "men-s-shirts"},
		{"leading and trailing junk", "  ***Apparel***  ", "apparel"},
		{"accents fold to ascii", "Café Crème", "cafe-creme"},
		{"scandinavian", "Blåbær & Køkken", "blabaer-kokken"},
		{"german sharp s", "Straßen Mode", "strassen-mode"},
		{"ligatures", "Œuvre Æther", "oeuvre-aether"},
		{"digits survive", "Size 42 Shoes", "size-42-shoes"},
		{"already a slug", "already-a-slug", "already-a-slug"},
		{"case folded", "APPAREL", "apparel"},
		{"emoji only folds to empty", "🎉🎉🎉", ""},
		{"cjk folds to empty", "服装", ""},
		{"mixed emoji and text", "Sale 🎉 Items", "sale-items"},
		{"underscores are separators", "spring_summer", "spring-summer"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Slugify(tt.in); got != tt.want {
				t.Errorf("Slugify(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestSlugifyTruncatesAndTrims(t *testing.T) {
	long := ""
	for i := 0; i < 200; i++ {
		long += "a"
	}
	got := Slugify(long)
	if len(got) != maxSlugBaseLen {
		t.Fatalf("len = %d, want %d", len(got), maxSlugBaseLen)
	}

	// Truncation must never leave a trailing dash.
	edge := ""
	for i := 0; i < maxSlugBaseLen-1; i++ {
		edge += "a"
	}
	edge += " tail"
	if got := Slugify(edge); got[len(got)-1] == '-' {
		t.Errorf("Slugify left a trailing dash: %q", got)
	}
}

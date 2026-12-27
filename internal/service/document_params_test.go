package service

import (
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/alikilicw/filecosystem-be/internal/contracts"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestNormalizeDocStepOrganize(t *testing.T) {
	refs := func(pairs ...int) []contracts.PageRef {
		out := []contracts.PageRef{}
		for i := 0; i < len(pairs); i += 2 {
			out = append(out, contracts.PageRef{Page: pairs[i], Rotate: pairs[i+1]})
		}
		return out
	}

	cases := []struct {
		name    string
		pages   []contracts.PageRef
		wantErr bool
		want    []contracts.PageRef
	}{
		{name: "reorder", pages: refs(2, 0, 1, 0, 3, 0), want: refs(2, 0, 1, 0, 3, 0)},
		{name: "delete", pages: refs(1, 0, 3, 0), want: refs(1, 0, 3, 0)},
		{name: "rotate folds negative", pages: refs(1, -90, 2, 0, 3, 450), want: refs(1, 270, 2, 0, 3, 90)},
		{name: "identity is nothing", pages: refs(1, 0, 2, 0, 3, 360), wantErr: true},
		{name: "empty", pages: refs(), wantErr: true},
		{name: "out of range", pages: refs(4, 0), wantErr: true},
		{name: "duplicate", pages: refs(1, 0, 1, 0), wantErr: true},
		{name: "odd angle", pages: refs(1, 45), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeDocStep(contracts.DocumentStep{Op: contracts.DocOrganize, Pages: tc.pages, At: 2}, 3)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.At != 0 || got.Files != nil {
				t.Fatalf("organize kept fields of another op: %+v", got)
			}
			if len(got.Pages) != len(tc.want) {
				t.Fatalf("got %+v, want %+v", got.Pages, tc.want)
			}
			for i := range tc.want {
				if got.Pages[i] != tc.want[i] {
					t.Fatalf("got %+v, want %+v", got.Pages, tc.want)
				}
			}
		})
	}
}

func TestNormalizeDocStepInsert(t *testing.T) {
	id := "5f0c2a8e-8c51-4a51-9d5c-3d7f7b1b0e11"
	ok := contracts.DocumentStep{Op: contracts.DocInsert, Files: []string{id}, At: 3}
	if _, err := normalizeDocStep(ok, 3); err != nil {
		t.Fatalf("insert at the end: %v", err)
	}
	for name, step := range map[string]contracts.DocumentStep{
		"no files":          {Op: contracts.DocInsert, At: 0},
		"bad id":            {Op: contracts.DocInsert, Files: []string{"nope"}},
		"at too far":        {Op: contracts.DocInsert, Files: []string{id}, At: 4},
		"negative":          {Op: contracts.DocInsert, Files: []string{id}, At: -1},
		"unknown op":        {Op: "shuffle"},
		"password too long": {Op: contracts.DocInsert, Files: []string{id}, Password: strings.Repeat("x", 128)},
	} {
		if _, err := normalizeDocStep(step, 3); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}

	locked, err := normalizeDocStep(contracts.DocumentStep{Op: contracts.DocInsert, Files: []string{id}, Password: "s3cret"}, 3)
	if err != nil || locked.Password != "s3cret" {
		t.Errorf("insert must keep its password, got %+v, %v", locked, err)
	}
}

func TestNormalizeDocStepExports(t *testing.T) {
	cases := []struct {
		name    string
		step    contracts.DocumentStep
		pages   int
		wantErr bool
		check   func(contracts.DocumentStep) bool
	}{
		{name: "split", step: contracts.DocumentStep{Op: contracts.DocSplit, Cuts: []int{2, 4}, Pages: []contracts.PageRef{{Page: 1}}}, pages: 5,
			check: func(s contracts.DocumentStep) bool { return slices.Equal(s.Cuts, []int{2, 4}) && s.Pages == nil }},
		{name: "split without cuts", step: contracts.DocumentStep{Op: contracts.DocSplit}, pages: 5, wantErr: true},
		{name: "split after the last page", step: contracts.DocumentStep{Op: contracts.DocSplit, Cuts: []int{5}}, pages: 5, wantErr: true},
		{name: "split out of order", step: contracts.DocumentStep{Op: contracts.DocSplit, Cuts: []int{3, 2}}, pages: 5, wantErr: true},
		{name: "split one page", step: contracts.DocumentStep{Op: contracts.DocSplit, Cuts: []int{1}}, pages: 1, wantErr: true},

		{name: "images jpg alias", step: contracts.DocumentStep{Op: contracts.DocImages, Format: "JPG", DPI: 150, Select: []int{1, 3}}, pages: 3,
			check: func(s contracts.DocumentStep) bool {
				return s.Format == contracts.FormatJPEG && s.DPI == 150 && slices.Equal(s.Select, []int{1, 3})
			}},
		{name: "images every page is all", step: contracts.DocumentStep{Op: contracts.DocImages, Format: "png", DPI: 72, Select: []int{1, 2}}, pages: 2,
			check: func(s contracts.DocumentStep) bool { return s.Select == nil }},
		{name: "images bad format", step: contracts.DocumentStep{Op: contracts.DocImages, Format: "gif", DPI: 150}, pages: 2, wantErr: true},
		{name: "images dpi too high", step: contracts.DocumentStep{Op: contracts.DocImages, Format: "png", DPI: 600}, pages: 2, wantErr: true},
		{name: "images page out of range", step: contracts.DocumentStep{Op: contracts.DocImages, Format: "png", DPI: 150, Select: []int{3}}, pages: 2, wantErr: true},

		{name: "protect", step: contracts.DocumentStep{Op: contracts.DocProtect, Password: "s3cret", Cuts: []int{1}}, pages: 2,
			check: func(s contracts.DocumentStep) bool { return s.Password == "s3cret" && s.Cuts == nil }},
		{name: "protect empty", step: contracts.DocumentStep{Op: contracts.DocProtect}, pages: 2, wantErr: true},
		{name: "protect too long", step: contracts.DocumentStep{Op: contracts.DocProtect, Password: strings.Repeat("x", 128)}, pages: 2, wantErr: true},

		{name: "compress default level", step: contracts.DocumentStep{Op: contracts.DocCompress, DPI: 150}, pages: 1,
			check: func(s contracts.DocumentStep) bool { return s.Level == contracts.CompressRecommended && s.DPI == 0 }},
		{name: "compress strong", step: contracts.DocumentStep{Op: contracts.DocCompress, Level: "strong"}, pages: 1,
			check: func(s contracts.DocumentStep) bool { return s.Level == contracts.CompressStrong }},
		{name: "compress bad level", step: contracts.DocumentStep{Op: contracts.DocCompress, Level: "max"}, pages: 1, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeDocStep(tc.step, tc.pages)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !tc.check(got) {
				t.Fatalf("unexpected %+v", got)
			}
		})
	}
	if !contracts.DocSplit.Exports() || contracts.DocOrganize.Exports() || contracts.DocCompress.Exports() {
		t.Fatal("Exports is wrong")
	}
}

// A password travels in the job message only: the job stored in the database
// must not carry it.
func TestNormalizeDocStepStamps(t *testing.T) {
	cases := []struct {
		name    string
		step    contracts.DocumentStep
		pages   int
		wantErr bool
		want    contracts.DocumentStep
	}{
		{name: "numbers defaults", step: contracts.DocumentStep{Op: contracts.DocPageNumbers, Color: "#ff0000"}, pages: 3,
			want: contracts.DocumentStep{Op: contracts.DocPageNumbers, Text: "{n}", Position: "bc", Start: 1, Size: "medium"}},
		{name: "numbers full", step: contracts.DocumentStep{Op: contracts.DocPageNumbers, Text: " Sayfa {n} / {total} ", Position: "tr", Start: 5, SkipFirst: true, Size: "large"}, pages: 3,
			want: contracts.DocumentStep{Op: contracts.DocPageNumbers, Text: "Sayfa {n} / {total}", Position: "tr", Start: 5, SkipFirst: true, Size: "large"}},
		{name: "numbers no {n}", step: contracts.DocumentStep{Op: contracts.DocPageNumbers, Text: "Sayfa"}, pages: 3, wantErr: true},
		{name: "numbers bad position", step: contracts.DocumentStep{Op: contracts.DocPageNumbers, Position: "c"}, pages: 3, wantErr: true},
		{name: "numbers negative start", step: contracts.DocumentStep{Op: contracts.DocPageNumbers, Start: -1}, pages: 3, wantErr: true},
		{name: "numbers skip only page", step: contracts.DocumentStep{Op: contracts.DocPageNumbers, SkipFirst: true}, pages: 1, wantErr: true},
		{name: "numbers two lines", step: contracts.DocumentStep{Op: contracts.DocPageNumbers, Text: "{n}\nx"}, pages: 3, wantErr: true},
		{name: "watermark defaults", step: contracts.DocumentStep{Op: contracts.DocWatermark, Text: "GİZLİ"}, pages: 1,
			want: contracts.DocumentStep{Op: contracts.DocWatermark, Text: "GİZLİ", Size: "medium", Color: "#808080", Opacity: 0.3}},
		{name: "watermark full", step: contracts.DocumentStep{Op: contracts.DocWatermark, Text: "Taslak", Size: "small", Color: "#C0392B", Opacity: 0.8, Diagonal: true}, pages: 1,
			want: contracts.DocumentStep{Op: contracts.DocWatermark, Text: "Taslak", Size: "small", Color: "#c0392b", Opacity: 0.8, Diagonal: true}},
		{name: "watermark blank", step: contracts.DocumentStep{Op: contracts.DocWatermark, Text: "   "}, pages: 1, wantErr: true},
		{name: "watermark too long", step: contracts.DocumentStep{Op: contracts.DocWatermark, Text: strings.Repeat("ş", 81)}, pages: 1, wantErr: true},
		{name: "watermark bad color", step: contracts.DocumentStep{Op: contracts.DocWatermark, Text: "x", Color: "red"}, pages: 1, wantErr: true},
		{name: "watermark faint", step: contracts.DocumentStep{Op: contracts.DocWatermark, Text: "x", Opacity: 0.05}, pages: 1, wantErr: true},
		{name: "watermark bad size", step: contracts.DocumentStep{Op: contracts.DocWatermark, Text: "x", Size: "huge"}, pages: 1, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeDocStep(tc.step, tc.pages)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want an error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
	if contracts.DocPageNumbers.Exports() || contracts.DocWatermark.Exports() {
		t.Fatal("page numbers and watermarks edit the document")
	}
}

func TestDocumentStepPasswordIsNotStored(t *testing.T) {
	raw, err := bson.Marshal(contracts.DocumentStep{Op: contracts.DocProtect, Password: "hunter2-secret"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "hunter2-secret") {
		t.Fatal("the password was written to BSON")
	}
}

func TestNormalizeDocStepCropAndSign(t *testing.T) {
	const id = "0d8e2f2c-5b8e-4d33-9a43-0d5d8a4a0c11"
	const other = "7a1c9e40-2b6d-4f8a-9c3e-5d4b2a1f0e22"
	box := func(x, y, w, h float64) *contracts.Box { return &contracts.Box{X: x, Y: y, W: w, H: h} }
	nan := math.NaN()
	cases := []struct {
		name    string
		step    contracts.DocumentStep
		wantErr bool
		want    contracts.DocumentStep
	}{
		{
			name: "crop rounds and keeps a selection",
			step: contracts.DocumentStep{Op: contracts.DocCrop, Box: box(0.1, 0.2, 0.30000004, 0.5), Select: []int{2}},
			want: contracts.DocumentStep{Op: contracts.DocCrop, Box: box(0.1, 0.2, 0.3, 0.5), Select: []int{2}},
		},
		{
			name: "crop of every page is the whole document",
			step: contracts.DocumentStep{Op: contracts.DocCrop, Box: box(0, 0, 0.5, 0.5), Select: []int{1, 2, 3}},
			want: contracts.DocumentStep{Op: contracts.DocCrop, Box: box(0, 0, 0.5, 0.5)},
		},
		{
			name: "crop pulls a rounded edge back onto the page",
			step: contracts.DocumentStep{Op: contracts.DocCrop, Box: box(0.5000004, 0, 0.5000004, 1)},
			want: contracts.DocumentStep{Op: contracts.DocCrop, Box: box(0.5, 0, 0.5, 1)},
		},
		{name: "crop of the whole page", step: contracts.DocumentStep{Op: contracts.DocCrop, Box: box(0, 0, 1, 1)}, wantErr: true},
		{name: "crop without a box", step: contracts.DocumentStep{Op: contracts.DocCrop}, wantErr: true},
		{name: "crop too small", step: contracts.DocumentStep{Op: contracts.DocCrop, Box: box(0, 0, 0.01, 0.5)}, wantErr: true},
		{name: "crop off the page", step: contracts.DocumentStep{Op: contracts.DocCrop, Box: box(0.6, 0, 0.5, 0.5)}, wantErr: true},
		{name: "crop NaN", step: contracts.DocumentStep{Op: contracts.DocCrop, Box: box(nan, 0, 0.5, 0.5)}, wantErr: true},
		{name: "crop bad selection", step: contracts.DocumentStep{Op: contracts.DocCrop, Box: box(0, 0, 0.5, 0.5), Select: []int{2, 1}}, wantErr: true},
		{
			name: "sign",
			step: contracts.DocumentStep{Op: contracts.DocSign, Files: []string{strings.ToUpper(id)}, Places: []contracts.Place{{Page: 3, Box: *box(0.5, 0.8, 0.3, 0.1)}}, Text: "dropped"},
			want: contracts.DocumentStep{Op: contracts.DocSign, Files: []string{id}, Places: []contracts.Place{{Page: 3, Box: *box(0.5, 0.8, 0.3, 0.1)}}},
		},
		{name: "sign without image", step: contracts.DocumentStep{Op: contracts.DocSign, Places: []contracts.Place{{Page: 1, Box: *box(0, 0, 0.1, 0.1)}}}, wantErr: true},
		{name: "sign with two images", step: contracts.DocumentStep{Op: contracts.DocSign, Files: []string{id, id}, Places: []contracts.Place{{Page: 1, Box: *box(0, 0, 0.1, 0.1)}}}, wantErr: true},
		{name: "sign nowhere", step: contracts.DocumentStep{Op: contracts.DocSign, Files: []string{id}}, wantErr: true},
		{name: "sign on a missing page", step: contracts.DocumentStep{Op: contracts.DocSign, Files: []string{id}, Places: []contracts.Place{{Page: 4, Box: *box(0, 0, 0.1, 0.1)}}}, wantErr: true},
		{name: "sign off the page", step: contracts.DocumentStep{Op: contracts.DocSign, Files: []string{id}, Places: []contracts.Place{{Page: 1, Box: *box(0.95, 0, 0.1, 0.1)}}}, wantErr: true},
		{
			name: "add image",
			step: contracts.DocumentStep{Op: contracts.DocAddImage, Files: []string{id}, Places: []contracts.Place{{Page: 2, Box: *box(0.1, 0.1, 0.5, 0.4)}}},
			want: contracts.DocumentStep{Op: contracts.DocAddImage, Files: []string{id}, Places: []contracts.Place{{Page: 2, Box: *box(0.1, 0.1, 0.5, 0.4)}}},
		},
		{
			name: "add two images",
			step: contracts.DocumentStep{Op: contracts.DocAddImage, Files: []string{id, other}, Places: []contracts.Place{{Page: 1, Box: *box(0, 0, 0.2, 0.2), Image: 1}, {Page: 1, Box: *box(0.5, 0.5, 0.2, 0.2)}}},
			want: contracts.DocumentStep{Op: contracts.DocAddImage, Files: []string{id, other}, Places: []contracts.Place{{Page: 1, Box: *box(0, 0, 0.2, 0.2), Image: 1}, {Page: 1, Box: *box(0.5, 0.5, 0.2, 0.2)}}},
		},
		{name: "add image with a missing image", step: contracts.DocumentStep{Op: contracts.DocAddImage, Files: []string{id}, Places: []contracts.Place{{Page: 1, Box: *box(0, 0, 0.2, 0.2), Image: 1}}}, wantErr: true},
		{name: "add image twice the same file", step: contracts.DocumentStep{Op: contracts.DocAddImage, Files: []string{id, id}, Places: []contracts.Place{{Page: 1, Box: *box(0, 0, 0.2, 0.2)}}}, wantErr: true},
		{name: "add image nowhere", step: contracts.DocumentStep{Op: contracts.DocAddImage, Files: []string{id}}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeDocStep(tc.step, 3)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("no error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}

	many := make([]contracts.Place, contracts.MaxPlaces+1)
	for i := range many {
		many[i] = contracts.Place{Page: 1, Box: *box(0, 0, 0.1, 0.1)}
	}
	if _, err := normalizeDocStep(contracts.DocumentStep{Op: contracts.DocSign, Files: []string{id}, Places: many}, 3); err == nil {
		t.Error("too many places: no error")
	}
}

func TestNormalizeDocStepOCR(t *testing.T) {
	ocr := func(langs []string, force bool) contracts.DocumentStep {
		return contracts.DocumentStep{Op: contracts.DocOCR, Langs: langs, Force: force}
	}
	cases := []struct {
		name    string
		step    contracts.DocumentStep
		pages   int
		wantErr bool
		want    contracts.DocumentStep
	}{
		{name: "no language reads all", step: ocr(nil, false), pages: 3, want: ocr([]string{"tur", "eng"}, false)},
		{name: "languages in order, once", step: ocr([]string{"eng", "tur", "eng"}, true), pages: 3, want: ocr([]string{"tur", "eng"}, true)},
		{name: "one language", step: ocr([]string{"eng"}, false), pages: 3, want: ocr([]string{"eng"}, false)},
		{name: "unknown language", step: ocr([]string{"deu"}, false), pages: 3, wantErr: true},
		{name: "too many pages", step: ocr(nil, false), pages: contracts.MaxOCRPages + 1, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeDocStep(tc.step, tc.pages)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("no error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestNormalizeDocStepWord(t *testing.T) {
	// Fields of other steps are dropped: a word step takes none.
	got, err := normalizeDocStep(contracts.DocumentStep{Op: contracts.DocWord, Format: "png", Force: true}, contracts.MaxWordPages)
	if err != nil {
		t.Fatal(err)
	}
	if want := (contracts.DocumentStep{Op: contracts.DocWord}); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if !contracts.DocWord.Exports() {
		t.Error("a word step must export: the next edit starts from the PDF")
	}
	if _, err := normalizeDocStep(contracts.DocumentStep{Op: contracts.DocWord}, contracts.MaxWordPages+1); err == nil {
		t.Error("too many pages: no error")
	}
}

func TestNormalizeDocStepFlattenAndPDFA(t *testing.T) {
	for _, op := range []contracts.DocStepOp{contracts.DocFlatten, contracts.DocPDFA} {
		got, err := normalizeDocStep(contracts.DocumentStep{Op: op, Text: "x", Force: true}, 3)
		if err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		if want := (contracts.DocumentStep{Op: op}); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, want %+v", op, got, want)
		}
	}
	if contracts.DocFlatten.Exports() {
		t.Error("flatten edits the document: the next tool works on its result")
	}
	if !contracts.DocPDFA.Exports() {
		t.Error("pdfa must export: an edit after it would break the conformance")
	}
}

func TestNormalizeSameWidth(t *testing.T) {
	as := []contracts.PageRef{{Page: 1}, {Page: 2}}
	got, err := normalizeDocStep(contracts.DocumentStep{Op: contracts.DocOrganize, Pages: as, SameWidth: true}, 2)
	if err != nil || !got.SameWidth {
		t.Fatalf("same width is a change by itself, got %+v, %v", got, err)
	}
	if _, err := normalizeDocStep(contracts.DocumentStep{Op: contracts.DocOrganize, Pages: as}, 2); err == nil {
		t.Fatal("pages as they are, without it, are no change")
	}
}

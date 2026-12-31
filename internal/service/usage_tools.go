package service

import (
	"slices"

	"github.com/alikilicw/filecosystem-be/internal/contracts"
	"github.com/alikilicw/filecosystem-be/internal/domain"
)

const (
	// unknownTool stands in for a tool name the API does not know, so a page
	// missing from usageTools shows up in the log instead of failing a job.
	unknownTool = "unknown"

	usageRemovePages = "remove_pages"
	usageReorder     = "reorder"
	usageRotate      = "rotate"
	usageSameWidth   = "same_width"
	usageConvert     = "convert"
	usageCompress    = "compress"
)

// usageTools is every tool page of a family and the index group it is listed
// in. Keep it in step with the *_TOOL_PAGES tables in the frontend's
// src/lib/tools.ts.
var usageTools = map[contracts.Kind]map[string]string{
	contracts.KindDocument: toolGroups(map[string][]string{
		"organize": {"merge", "split", "organize", "rotate", "delete-pages", "extract-pages", "crop"},
		"optimize": {"compress", "ocr", "repair"},
		"annotate": {"add-page-numbers", "watermark", "sign", "add-image"},
		"fromPdf":  {"pdf-to-word", "pdf-to-jpg", "pdf-to-png", "pdf-to-pdfa"},
		"toPdf":    {"scan", "jpg-to-pdf", "word-to-pdf", "excel-to-pdf", "powerpoint-to-pdf", "html-to-pdf"},
		"security": {"protect", "unlock", "flatten"},
	}),
	contracts.KindImage: toolGroups(map[string][]string{
		"edit":     {"editor", "resize", "crop", "rotate", "flip"},
		"optimize": {"compress"},
		"convert": {
			"convert", "heic-to-jpg", "webp-to-jpg", "webp-to-png", "png-to-jpg",
			"jpg-to-png", "jpg-to-webp", "png-to-webp", "avif-to-jpg",
		},
		"effects": {"pixelate", "black-and-white"},
	}),
	contracts.KindAudio: toolGroups(map[string][]string{
		"edit":     {"trim", "merge", "volume", "fade", "speed", "pitch"},
		"clean":    {"remove-noise", "remove-silence"},
		"optimize": {"compress"},
		"convert": {
			"convert", "wav-to-mp3", "mp3-to-wav", "m4a-to-mp3", "flac-to-mp3", "ogg-to-mp3", "opus-to-mp3",
		},
	}),
}

func toolGroups(groups map[string][]string) map[string]string {
	out := make(map[string]string)
	for group, tools := range groups {
		for _, tool := range tools {
			out[tool] = group
		}
	}
	return out
}

// usageOf labels a job for the usage log. The tool is what the client says it
// is; what the job does is worked out from the request itself.
func usageOf(kind contracts.Kind, tool string, operations ...string) domain.JobUsage {
	group, ok := usageTools[kind][tool]
	if !ok {
		tool, group = unknownTool, unknownTool
	}
	return domain.JobUsage{Group: group, Tool: tool, Operations: operations}
}

// documentOperations names what a document step does. One organize step can
// drop, turn and reorder pages at once, so it is named by those instead. The
// step must have been through normalizeDocStep.
func documentOperations(step contracts.DocumentStep, pageCount int) []string {
	if step.Op != contracts.DocOrganize {
		return []string{string(step.Op)}
	}
	var out []string
	if len(step.Pages) < pageCount {
		out = append(out, usageRemovePages)
	}
	if slices.ContainsFunc(step.Pages, func(p contracts.PageRef) bool { return p.Rotate != 0 }) {
		out = append(out, usageRotate)
	}
	if !slices.IsSortedFunc(step.Pages, func(a, b contracts.PageRef) int { return a.Page - b.Page }) {
		out = append(out, usageReorder)
	}
	if step.SameWidth {
		out = append(out, usageSameWidth)
	}
	return out
}

// encodedOperations names an image or audio edit: its step, if it has one,
// and what changed about how the result is written.
func encodedOperations(step string, converted bool) []string {
	var out []string
	if step != "" {
		out = append(out, step)
	}
	if converted {
		out = append(out, usageConvert)
	}
	if len(out) == 0 {
		out = append(out, usageCompress)
	}
	return out
}

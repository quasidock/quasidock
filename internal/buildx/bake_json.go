package buildx

import (
	"bytes"
	"strings"

	"github.com/hashicorp/hcl/v2"
	hcljson "github.com/hashicorp/hcl/v2/json"
)

func parseJSONFile(data []byte, filename string) (*hcl.File, hcl.Diagnostics) {
	return hcljson.Parse(data, filename)
}

func sniffBakeFormat(filename string, data []byte) string {
	lower := strings.ToLower(filename)
	switch {
	case strings.HasSuffix(lower, ".json"):
		return "json"
	case strings.HasSuffix(lower, ".hcl"):
		return "hcl"
	case strings.HasSuffix(lower, ".yml") || strings.HasSuffix(lower, ".yaml"):
		return "compose"
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		return "json"
	}
	if bytes.Contains(trimmed, []byte("services:")) {
		return "compose"
	}
	return "hcl"
}

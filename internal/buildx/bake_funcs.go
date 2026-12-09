package buildx

import (
	"regexp"
	"strings"
	"time"

	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"
)

var sanitizeInvalidChars = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

var sanitizeFunc = function.New(&function.Spec{
	Description: "Replaces characters outside [a-zA-Z0-9_-] with underscores.",
	Params: []function.Parameter{
		{Name: "str", Type: cty.String},
	},
	Type: function.StaticReturnType(cty.String),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		return cty.StringVal(sanitizeInvalidChars.ReplaceAllString(args[0].AsString(), "_")), nil
	},
})

var timestampFunc = function.New(&function.Spec{
	Description: "Returns the current UTC timestamp in RFC3339 format.",
	Params:      nil,
	Type:        function.StaticReturnType(cty.String),
	Impl: func(_ []cty.Value, _ cty.Type) (cty.Value, error) {
		return cty.StringVal(time.Now().UTC().Format(time.RFC3339)), nil
	},
})

func bakeFunctions() map[string]function.Function {
	return map[string]function.Function{
		"abs":              stdlib.AbsoluteFunc,
		"add":              stdlib.AddFunc,
		"and":              stdlib.AndFunc,
		"ceil":             stdlib.CeilFunc,
		"chomp":            stdlib.ChompFunc,
		"chunklist":        stdlib.ChunklistFunc,
		"coalesce":         stdlib.CoalesceFunc,
		"coalescelist":     stdlib.CoalesceListFunc,
		"compact":          stdlib.CompactFunc,
		"concat":           stdlib.ConcatFunc,
		"contains":         stdlib.ContainsFunc,
		"csvdecode":        stdlib.CSVDecodeFunc,
		"distinct":         stdlib.DistinctFunc,
		"divide":           stdlib.DivideFunc,
		"element":          stdlib.ElementFunc,
		"equal":            stdlib.EqualFunc,
		"flatten":          stdlib.FlattenFunc,
		"floor":            stdlib.FloorFunc,
		"format":           stdlib.FormatFunc,
		"formatdate":       stdlib.FormatDateFunc,
		"formatlist":       stdlib.FormatListFunc,
		"greaterthan":      stdlib.GreaterThanFunc,
		"greaterthanoreq":  stdlib.GreaterThanOrEqualToFunc,
		"hasindex":         stdlib.HasIndexFunc,
		"indent":           stdlib.IndentFunc,
		"index":            stdlib.IndexFunc,
		"int":              stdlib.IntFunc,
		"join":             stdlib.JoinFunc,
		"jsondecode":       stdlib.JSONDecodeFunc,
		"jsonencode":       stdlib.JSONEncodeFunc,
		"keys":             stdlib.KeysFunc,
		"length":           stdlib.LengthFunc,
		"lessthan":         stdlib.LessThanFunc,
		"lessthanoreq":     stdlib.LessThanOrEqualToFunc,
		"log":              stdlib.LogFunc,
		"lookup":           stdlib.LookupFunc,
		"lower":            stdlib.LowerFunc,
		"max":              stdlib.MaxFunc,
		"merge":            stdlib.MergeFunc,
		"min":              stdlib.MinFunc,
		"modulo":           stdlib.ModuloFunc,
		"multiply":         stdlib.MultiplyFunc,
		"negate":           stdlib.NegateFunc,
		"not":              stdlib.NotFunc,
		"notequal":         stdlib.NotEqualFunc,
		"or":               stdlib.OrFunc,
		"parseint":         stdlib.ParseIntFunc,
		"pow":              stdlib.PowFunc,
		"range":            stdlib.RangeFunc,
		"regex":            stdlib.RegexFunc,
		"regexall":         stdlib.RegexAllFunc,
		"regexreplace":     stdlib.RegexReplaceFunc,
		"replace":          stdlib.ReplaceFunc,
		"reverse":          stdlib.ReverseListFunc,
		"reversestr":       stdlib.ReverseFunc,
		"sanitize":         sanitizeFunc,
		"setintersection":  stdlib.SetIntersectionFunc,
		"setproduct":       stdlib.SetProductFunc,
		"setsubtract":      stdlib.SetSubtractFunc,
		"setsymdiff":       stdlib.SetSymmetricDifferenceFunc,
		"setunion":         stdlib.SetUnionFunc,
		"signum":           stdlib.SignumFunc,
		"slice":            stdlib.SliceFunc,
		"sort":             stdlib.SortFunc,
		"split":            stdlib.SplitFunc,
		"strlen":           stdlib.StrlenFunc,
		"substr":           stdlib.SubstrFunc,
		"subtract":         stdlib.SubtractFunc,
		"timeadd":          stdlib.TimeAddFunc,
		"timestamp":        timestampFunc,
		"title":            stdlib.TitleFunc,
		"trim":             stdlib.TrimFunc,
		"trimprefix":       stdlib.TrimPrefixFunc,
		"trimspace":        stdlib.TrimSpaceFunc,
		"trimsuffix":       stdlib.TrimSuffixFunc,
		"upper":            stdlib.UpperFunc,
		"values":           stdlib.ValuesFunc,
		"zipmap":           stdlib.ZipmapFunc,
		"tolower":          stdlib.LowerFunc,
		"toupper":          stdlib.UpperFunc,
		"indexof":          stdlib.IndexFunc,
		"trim_prefix":      stdlib.TrimPrefixFunc,
		"trim_suffix":      stdlib.TrimSuffixFunc,
		"trim_space":       stdlib.TrimSpaceFunc,
		"contains_element": stdlib.ContainsFunc,
		"startswith": function.New(&function.Spec{
			Params: []function.Parameter{
				{Name: "str", Type: cty.String},
				{Name: "prefix", Type: cty.String},
			},
			Type: function.StaticReturnType(cty.Bool),
			Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
				return cty.BoolVal(strings.HasPrefix(args[0].AsString(), args[1].AsString())), nil
			},
		}),
		"endswith": function.New(&function.Spec{
			Params: []function.Parameter{
				{Name: "str", Type: cty.String},
				{Name: "suffix", Type: cty.String},
			},
			Type: function.StaticReturnType(cty.Bool),
			Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
				return cty.BoolVal(strings.HasSuffix(args[0].AsString(), args[1].AsString())), nil
			},
		}),
	}
}

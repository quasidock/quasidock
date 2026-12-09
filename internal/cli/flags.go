package cli

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

const nonInterspersedAnnotation = "quasidock.nonInterspersed"

type exitError struct {
	code uint32
	err  error
}

func (e *exitError) Error() string {
	if e.err == nil {
		return fmt.Sprintf("exit status %d", e.code)
	}
	return e.err.Error()
}

func (e *exitError) Unwrap() error {
	return e.err
}

func withCode(code uint32, err error) error {
	if err == nil && code == 0 {
		return nil
	}
	if err != nil && code == 0 {
		code = 1
	}
	return &exitError{code: code, err: err}
}

// funcValue implements pflag.Value for repeatable or validated string flags
// without splitting values on commas (unlike pflag.StringSlice).
type funcValue struct {
	fn       func(string) error
	typeName string
	current  string
}

func newFuncValue(typeName string, fn func(string) error) *funcValue {
	return &funcValue{typeName: typeName, fn: fn}
}

func (v *funcValue) String() string { return v.current }

func (v *funcValue) Set(value string) error {
	if err := v.fn(value); err != nil {
		return err
	}
	v.current = value
	return nil
}

func (v *funcValue) Type() string {
	if v.typeName == "" {
		return "string"
	}
	return v.typeName
}

// tailValue implements pflag.Value for logs -n/--tail, accepting "all" or a
// non-negative integer.
type tailValue struct {
	lines *int
}

func (v *tailValue) String() string {
	if v.lines == nil || *v.lines < 0 {
		return "all"
	}
	return strconv.Itoa(*v.lines)
}

func (v *tailValue) Set(value string) error {
	if value == "all" {
		*v.lines = -1
		return nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 {
		return fmt.Errorf("invalid --tail %q: expected non-negative integer or \"all\"", value)
	}
	*v.lines = n
	return nil
}

func (v *tailValue) Type() string { return "LINES" }

func newFlagSet(name string, interspersed bool) *pflag.FlagSet {
	fs := pflag.NewFlagSet(name, pflag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.SetInterspersed(interspersed)
	return fs
}

func setNonInterspersed(cmd *cobra.Command) {
	cmd.Flags().SetInterspersed(false)
	if cmd.Annotations == nil {
		cmd.Annotations = make(map[string]string)
	}
	cmd.Annotations[nonInterspersedAnnotation] = "true"
}

func parseFlagSet(fs *pflag.FlagSet, interspersed bool, args []string) error {
	return fs.Parse(normalizeEmptyShortAssigns(fs, interspersed, args))
}

// normalizeEmptyShortAssigns rewrites 3-character "-x=" tokens to "--long="
// when x is a registered shorthand on fs. pflag@v1.0.9 treats "-x=" as passing
// "=" as the flag value because parseSingleShortArg checks len(shorthands) > 2.
func normalizeEmptyShortAssigns(fs *pflag.FlagSet, interspersed bool, args []string) []string {
	if fs == nil || len(args) == 0 {
		return args
	}
	var out []string
	expectVal := false
	for i, arg := range args {
		if expectVal {
			expectVal = false
			continue
		}
		if arg == "--" {
			break
		}
		if len(arg) == 0 || arg[0] != '-' || arg == "-" {
			if !interspersed {
				break
			}
			continue
		}
		if strings.HasPrefix(arg, "--") {
			name, _, hasEq := strings.Cut(arg[2:], "=")
			if !hasEq {
				if f := fs.Lookup(name); f != nil && f.NoOptDefVal == "" {
					expectVal = true
				}
			}
			continue
		}
		shorthands := arg[1:]
		if len(shorthands) == 2 && shorthands[1] == '=' {
			if f := fs.ShorthandLookup(string(shorthands[0])); f != nil {
				if out == nil {
					out = slices.Clone(args)
				}
				out[i] = "--" + f.Name + "="
				continue
			}
		}
		for j := 0; j < len(shorthands); j++ {
			c := shorthands[j]
			if j+1 < len(shorthands) && shorthands[j+1] == '=' {
				break
			}
			f := fs.ShorthandLookup(string(c))
			if f == nil {
				break
			}
			if f.NoOptDefVal == "" {
				if j+1 == len(shorthands) {
					expectVal = true
				}
				break
			}
		}
	}
	if out != nil {
		return out
	}
	return args
}

func normalizeDispatchArgs(root *cobra.Command, args []string) []string {
	if root == nil || len(args) == 0 {
		return args
	}
	cur := root
	var out []string
	expectVal := false
	for i, arg := range args {
		if expectVal {
			expectVal = false
			continue
		}
		if arg == "--" {
			break
		}
		if len(arg) == 0 || arg[0] != '-' || arg == "-" {
			var next *cobra.Command
			for _, sub := range cur.Commands() {
				if sub.Name() == arg || sub.HasAlias(arg) {
					next = sub
					break
				}
			}
			if next != nil {
				cur = next
				continue
			}
			if cur.Annotations[nonInterspersedAnnotation] == "true" {
				break
			}
			continue
		}
		if cur.Name() == "compose" && cur.Parent() == root {
			var rewritten string
			switch {
			case arg == "-f":
				rewritten = "--file"
				expectVal = true
			case strings.HasPrefix(arg, "-f="):
				rewritten = "--file=" + arg[3:]
			case strings.HasPrefix(arg, "-f") && len(arg) > 2:
				rewritten = "--file=" + arg[2:]
			case arg == "-p":
				rewritten = "--project-name"
				expectVal = true
			case strings.HasPrefix(arg, "-p="):
				rewritten = "--project-name=" + arg[3:]
			case strings.HasPrefix(arg, "-p") && len(arg) > 2:
				rewritten = "--project-name=" + arg[2:]
			}
			if rewritten != "" {
				if out == nil {
					out = slices.Clone(args)
				}
				out[i] = rewritten
				continue
			}
		}
		if strings.HasPrefix(arg, "--") {
			name, _, hasEq := strings.Cut(arg[2:], "=")
			if !hasEq {
				if f := findFlagOnCommand(cur, name); f != nil && f.NoOptDefVal == "" {
					expectVal = true
				}
			}
			continue
		}
		shorthands := arg[1:]
		if len(shorthands) == 2 && shorthands[1] == '=' {
			if f := findShorthandOnCommand(cur, shorthands[0]); f != nil {
				if out == nil {
					out = slices.Clone(args)
				}
				out[i] = "--" + f.Name + "="
				continue
			}
		}
		for j := 0; j < len(shorthands); j++ {
			c := shorthands[j]
			if j+1 < len(shorthands) && shorthands[j+1] == '=' {
				break
			}
			f := findShorthandOnCommand(cur, c)
			if f == nil {
				break
			}
			if f.NoOptDefVal == "" {
				if j+1 == len(shorthands) {
					expectVal = true
				}
				break
			}
		}
	}
	if out != nil {
		return out
	}
	return args
}

func findFlagOnCommand(cmd *cobra.Command, name string) *pflag.Flag {
	if f := cmd.Flags().Lookup(name); f != nil {
		return f
	}
	return cmd.InheritedFlags().Lookup(name)
}

func findShorthandOnCommand(cmd *cobra.Command, c byte) *pflag.Flag {
	if f := cmd.Flags().ShorthandLookup(string(c)); f != nil {
		return f
	}
	return cmd.InheritedFlags().ShorthandLookup(string(c))
}

func missingSubcommandRunE(cmd *cobra.Command, _ []string) error {
	return errors.New(strings.TrimRight(cmd.UsageString(), "\n"))
}

func rejectDashArgs(args []string, dash int, allowBareDash bool, usageText string) error {
	for i, arg := range args {
		if arg == "" {
			return errors.New(usageText)
		}
		if (dash == -1 || i < dash) && strings.HasPrefix(arg, "-") {
			if allowBareDash && arg == "-" {
				continue
			}
			return errors.New(usageText)
		}
	}
	return nil
}

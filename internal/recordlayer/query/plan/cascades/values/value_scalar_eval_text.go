// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"fdb.dev/internal/unicode15"
)

// scalarStringArg returns the sole argument of a one-argument string function;
// a missing, NULL or non-string argument declines.
func scalarStringArg(args []any) (string, bool) {
	if len(args) != 1 || args[0] == nil {
		return "", false
	}
	s, ok := args[0].(string)
	return s, ok
}

func evalScalarUpper(_ string, args []any) (any, error) {
	s, ok := scalarStringArg(args)
	if !ok {
		return nil, nil
	}
	return unicode15.ToUpperString(s), nil
}

func evalScalarLower(_ string, args []any) (any, error) {
	s, ok := scalarStringArg(args)
	if !ok {
		return nil, nil
	}
	return unicode15.ToLowerString(s), nil
}

func evalScalarLength(_ string, args []any) (any, error) {
	// Rune count. Go accepts []byte for symmetry with OCTET_LENGTH
	// (byte count there, rune count here).
	if len(args) != 1 || args[0] == nil {
		return nil, nil
	}
	switch v := args[0].(type) {
	case string:
		return int64(utf8.RuneCountInString(v)), nil
	case []byte:
		return int64(utf8.RuneCount(v)), nil
	}
	return nil, nil
}

func evalScalarOctetLength(_ string, args []any) (any, error) {
	if len(args) != 1 || args[0] == nil {
		return nil, nil
	}
	switch v := args[0].(type) {
	case string:
		return int64(len(v)), nil
	case []byte:
		return int64(len(v)), nil
	}
	return nil, nil
}

func evalScalarTrim(_ string, args []any) (any, error) {
	s, ok := scalarStringArg(args)
	if !ok {
		return nil, nil
	}
	return strings.TrimSpace(s), nil
}

func evalScalarLTrim(_ string, args []any) (any, error) {
	s, ok := scalarStringArg(args)
	if !ok {
		return nil, nil
	}
	return strings.TrimLeft(s, " \t\n\r"), nil
}

func evalScalarRTrim(_ string, args []any) (any, error) {
	s, ok := scalarStringArg(args)
	if !ok {
		return nil, nil
	}
	return strings.TrimRight(s, " \t\n\r"), nil
}

func evalScalarConcat(_ string, args []any) (any, error) {
	// Postgres CONCAT semantics — NULL skips, doesn't poison (unlike
	// MySQL CONCAT, which returns NULL if any arg is NULL).
	// Pinned by trim_concat.yaml.
	var b strings.Builder
	for _, a := range args {
		if a == nil {
			continue
		}
		b.WriteString(scalarArgString(a))
	}
	return b.String(), nil
}

func evalScalarConcatWS(_ string, args []any) (any, error) {
	// CONCAT With Separator — MySQL semantics: first arg is the
	// separator (NULL → result is NULL); remaining args are
	// concatenated with the separator between non-NULL values.
	// NULL elements are skipped.
	if len(args) < 1 || args[0] == nil {
		return nil, nil
	}
	sep, ok := args[0].(string)
	if !ok {
		return nil, nil
	}
	var b strings.Builder
	first := true
	for _, a := range args[1:] {
		if a == nil {
			continue
		}
		if !first {
			b.WriteString(sep)
		}
		b.WriteString(scalarArgString(a))
		first = false
	}
	return b.String(), nil
}

func evalScalarSubstring(_ string, args []any) (any, error) {
	// SUBSTRING(s, pos[, len]) — 1-based position per SQL standard.
	// pos < 1 normalises to 1.
	if len(args) < 2 || args[0] == nil || args[1] == nil {
		return nil, nil
	}
	s := scalarArgString(args[0])
	pos, ok := scalarFnInt64Arg(args[1])
	if !ok {
		return nil, nil
	}
	if pos < 1 {
		pos = 1
	}
	runes := []rune(s)
	start := int(pos) - 1
	if start >= len(runes) {
		return "", nil
	}
	if len(args) >= 3 {
		if args[2] == nil {
			return nil, nil
		}
		n, ok := scalarFnInt64Arg(args[2])
		if !ok {
			return nil, nil
		}
		end := start + int(n)
		if end > len(runes) {
			end = len(runes)
		}
		if end < start {
			return "", nil
		}
		return string(runes[start:end]), nil
	}
	return string(runes[start:]), nil
}

func evalScalarReplace(_ string, args []any) (any, error) {
	// REPLACE(s, from, to). NULL `to` is treated as empty.
	// Non-string args coerce via fmt.Sprintf("%v", v).
	if len(args) != 3 || args[0] == nil || args[1] == nil {
		return nil, nil
	}
	toStr := ""
	if args[2] != nil {
		toStr = scalarArgString(args[2])
	}
	return strings.ReplaceAll(scalarArgString(args[0]), scalarArgString(args[1]), toStr), nil
}

func evalScalarReverse(_ string, args []any) (any, error) {
	// String reverse — rune-aware so multibyte UTF-8 stays valid.
	if len(args) != 1 || args[0] == nil {
		return nil, nil
	}
	s := scalarArgString(args[0])
	runes := []rune(s)
	for i, j := 0, len(runes)-1; i < j; i, j = i+1, j-1 {
		runes[i], runes[j] = runes[j], runes[i]
	}
	return string(runes), nil
}

func evalScalarPosition(_ string, args []any) (any, error) {
	// POSITION(substr, str) — 1-based rune index of first match,
	// 0 if not found (not the `POSITION(substr IN str)` SQL-standard
	// grammar shape).
	if len(args) != 2 || args[0] == nil || args[1] == nil {
		return nil, nil
	}
	needle := scalarArgString(args[0])
	haystack := scalarArgString(args[1])
	byteIdx := strings.Index(haystack, needle)
	if byteIdx < 0 {
		return int64(0), nil
	}
	return int64(utf8.RuneCountInString(haystack[:byteIdx]) + 1), nil
}

func evalScalarLeft(_ string, args []any) (any, error) {
	// LEFT(str, n) — first n runes; whole string if n ≥ length.
	if len(args) != 2 || args[0] == nil || args[1] == nil {
		return nil, nil
	}
	s := scalarArgString(args[0])
	n, ok := scalarFnInt64Arg(args[1])
	if !ok {
		return nil, nil
	}
	if n < 0 {
		n = 0
	}
	runes := []rune(s)
	if int(n) >= len(runes) {
		return s, nil
	}
	return string(runes[:n]), nil
}

func evalScalarRight(_ string, args []any) (any, error) {
	// RIGHT(str, n) — last n runes; whole string if n ≥ length.
	if len(args) != 2 || args[0] == nil || args[1] == nil {
		return nil, nil
	}
	s := scalarArgString(args[0])
	n, ok := scalarFnInt64Arg(args[1])
	if !ok {
		return nil, nil
	}
	if n < 0 {
		n = 0
	}
	runes := []rune(s)
	if int(n) >= len(runes) {
		return s, nil
	}
	return string(runes[len(runes)-int(n):]), nil
}

func evalScalarDatePart(name string, args []any) (any, error) {
	s, ok := scalarStringArg(args)
	if !ok {
		return nil, nil
	}
	// The texts a CAST reads, and a time of day for HOUR/MINUTE/SECOND.
	t, err := ParseTemporalText(s)
	if err != nil {
		if tod, todErr := time.Parse("15:04:05", strings.TrimSpace(s)); todErr == nil {
			t, err = tod, nil
		}
	}
	if err != nil {
		// A non-NULL string that parses as NO supported date/time
		// layout is DATA-DEPENDENT garbage input — a typed 22023,
		// like SQRT(negative), never a silent NULL. The NULL-degrade
		// contract covers TYPE declines (non-string, wrong arity),
		// not malformed data: folding a typo to NULL silently
		// corrupts an INSERT.
		return nil, &InvalidArgumentError{Message: fmt.Sprintf("cannot extract %s from %q: not a date/time value", name, s)}
	}
	return datePartFromTime(name, t.UTC()), nil
}

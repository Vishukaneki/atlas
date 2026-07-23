// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package redshift

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"ariga.io/atlas/sql/schema"
)

// OtherType represents a Redshift-native type without a matching core schema
// type, such as SUPER or HLLSKETCH.
type OtherType struct {
	schema.Type
	T string
}

var typePattern = regexp.MustCompile(`^([a-z0-9 ]+?)(?:\(\s*(\d+)\s*(?:,\s*(\d+)\s*)?\))?$`)

// ParseType converts a Redshift type name to its Atlas representation.
func ParseType(raw string) (schema.Type, error) {
	raw = strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(raw)), " "))
	m := typePattern.FindStringSubmatch(raw)
	if len(m) == 0 {
		return nil, fmt.Errorf("invalid type %q", raw)
	}
	name := canonicalType(m[1])
	size, err := number(m[2])
	if err != nil {
		return nil, err
	}
	scale, err := number(m[3])
	if err != nil {
		return nil, err
	}
	switch name {
	case "boolean":
		return &schema.BoolType{T: name}, nil
	case "smallint", "integer", "bigint":
		return &schema.IntegerType{T: name}, nil
	case "real", "double precision":
		return &schema.FloatType{T: name}, nil
	case "decimal":
		if (m[2] != "" && size == 0) || size > 38 || scale > size {
			return nil, fmt.Errorf("invalid Redshift decimal precision/scale %q", raw)
		}
		return &schema.DecimalType{T: name, Precision: size, Scale: scale}, nil
	case "character":
		if (m[2] != "" && size == 0) || size > 4096 {
			return nil, fmt.Errorf("invalid Redshift character size %q", raw)
		}
		return &schema.StringType{T: name, Size: size}, nil
	case "character varying":
		if (m[2] != "" && size == 0) || size > 65535 {
			return nil, fmt.Errorf("invalid Redshift character varying size %q", raw)
		}
		return &schema.StringType{T: name, Size: size}, nil
	case "date", "time without time zone", "time with time zone", "timestamp without time zone", "timestamp with time zone":
		return &schema.TimeType{T: name}, nil
	case "varbyte":
		if m[2] != "" && size == 0 {
			return nil, fmt.Errorf("invalid Redshift varbyte size %q", raw)
		}
		var n *int
		if size > 0 {
			n = &size
		}
		return &schema.BinaryType{T: name, Size: n}, nil
	case "geometry", "geography":
		return &schema.SpatialType{T: name}, nil
	case "super", "hllsketch", "interval year to month", "interval day to second":
		return &OtherType{T: name}, nil
	default:
		return nil, fmt.Errorf("unsupported Redshift type %q", raw)
	}
}

// FormatType converts an Atlas type to canonical Redshift SQL.
func FormatType(t schema.Type) (string, error) {
	switch t := t.(type) {
	case *schema.BoolType:
		return "boolean", nil
	case *schema.IntegerType:
		return supportedName(t.T, "smallint", "integer", "bigint")
	case *schema.FloatType:
		return supportedName(t.T, "real", "double precision")
	case *schema.DecimalType:
		if t.Precision > 38 || t.Scale > t.Precision {
			return "", fmt.Errorf("redshift: invalid decimal precision/scale (%d,%d)", t.Precision, t.Scale)
		}
		return sized("decimal", t.Precision, t.Scale), nil
	case *schema.StringType:
		name, err := supportedName(t.T, "character", "character varying")
		if err != nil {
			return "", err
		}
		size := t.Size
		switch name {
		case "character":
			if size == 0 {
				size = 1
			}
			if size < 1 || size > 4096 {
				return "", fmt.Errorf("redshift: character size %d is outside the range 1..4096", size)
			}
		case "character varying":
			if size == 0 {
				size = 256
			}
			if size < 1 || size > 65535 {
				return "", fmt.Errorf("redshift: character varying size %d is outside the range 1..65535", size)
			}
		}
		return sized(name, size, 0), nil
	case *schema.TimeType:
		if t.Precision != nil || t.Scale != nil {
			return "", fmt.Errorf("redshift: time precision is not supported")
		}
		return supportedName(t.T, "date", "time without time zone", "time with time zone", "timestamp without time zone", "timestamp with time zone")
	case *schema.BinaryType:
		if t.Size == nil {
			return "varbyte", nil
		}
		return sized("varbyte", *t.Size, 0), nil
	case *schema.SpatialType:
		return supportedName(t.T, "geometry", "geography")
	case *OtherType:
		return supportedName(t.T, "super", "hllsketch", "interval year to month", "interval day to second")
	case *schema.UnsupportedType:
		return "", fmt.Errorf("redshift: unsupported type %q", t.T)
	default:
		return "", fmt.Errorf("redshift: invalid schema type %T", t)
	}
}

func supportedName(name string, supported ...string) (string, error) {
	name = canonicalType(name)
	for _, candidate := range supported {
		if name == candidate {
			return name, nil
		}
	}
	return "", fmt.Errorf("redshift: unsupported type %q", name)
}

func canonicalType(t string) string {
	switch strings.ToLower(strings.Join(strings.Fields(t), " ")) {
	case "bool":
		return "boolean"
	case "int2":
		return "smallint"
	case "int", "int4":
		return "integer"
	case "int8":
		return "bigint"
	case "numeric":
		return "decimal"
	case "float", "float8":
		return "double precision"
	case "float4":
		return "real"
	case "char", "nchar", "bpchar":
		return "character"
	case "varchar", "nvarchar", "text":
		return "character varying"
	case "time", "time without time zone":
		return "time without time zone"
	case "timetz", "time with time zone":
		return "time with time zone"
	case "timestamp", "timestamp without time zone":
		return "timestamp without time zone"
	case "timestamptz", "timestamp with time zone":
		return "timestamp with time zone"
	case "varbinary", "binary varying":
		return "varbyte"
	default:
		return strings.ToLower(strings.Join(strings.Fields(t), " "))
	}
}

func number(s string) (int, error) {
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("invalid type size %q: %w", s, err)
	}
	return n, nil
}

func sized(name string, size, scale int) string {
	if size == 0 {
		return name
	}
	if scale == 0 {
		return fmt.Sprintf("%s(%d)", name, size)
	}
	return fmt.Sprintf("%s(%d,%d)", name, size, scale)
}

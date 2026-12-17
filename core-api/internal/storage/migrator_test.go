package storage

import (
	"errors"
	"testing"
)

func TestIdempotentErrMatchesLowercase42p07(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{errors.New(`ERROR: relation "books" already exists (SQLSTATE 42P07)`), true},
		{errors.New(`SQLSTATE 42701: duplicate column`), true},
		{errors.New(`duplicate column name: foo`), true},
		{errors.New(`syntax error at or near "FROM"`), false},
	}
	for _, tc := range cases {
		if got := idempotentErr(tc.err); got != tc.want {
			t.Fatalf("idempotentErr(%q) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

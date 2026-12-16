package main

import "testing"

func TestEventSource(t *testing.T) {
	tests := map[string]string{
		`{"Records":[{"eventSource":"aws:ses","ses":{}}]}`:                      "aws:ses",
		`{"Records":[{"eventVersion":"2.1","eventSource":"aws:s3","s3":{}}]}`:   "aws:s3",
		`{"Records":[{"EventSource":"aws:sns","EventVersion":"1.0","Sns":{}}]}`: "aws:sns",
	}
	for payload, want := range tests {
		got, err := eventSource([]byte(payload))
		if err != nil || got != want {
			t.Errorf("eventSource(%s) = %q, %v; want %q", payload, got, err, want)
		}
	}
	for _, bad := range []string{`{}`, `not json`} {
		if _, err := eventSource([]byte(bad)); err == nil {
			t.Errorf("expected error for %s", bad)
		}
	}
}

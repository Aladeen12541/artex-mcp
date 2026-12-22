package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandler(t *testing.T) {
	srv := httptest.NewServer(handler())
	defer srv.Close()
	cases := []struct {
		method, path string
		code         int
		marker       bool
	}{
		{"GET", "/", 200, true},
		{"GET", "/login", 200, false},
		{"POST", "/login", 401, false},
		{"GET", "/healthz", 200, false},
		{"GET", "/nothing", 404, false},
	}
	for _, c := range cases {
		req, _ := http.NewRequest(c.method, srv.URL+c.path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != c.code || strings.Contains(string(b), Marker) != c.marker {
			t.Errorf("%s %s: HTTP %d, marker %t; want %d, %t", c.method, c.path, resp.StatusCode, strings.Contains(string(b), Marker), c.code, c.marker)
		}
	}
	if err := check(srv.URL + "/healthz"); err != nil {
		t.Errorf("probe: %v", err)
	}
	if err := check(srv.URL + "/nothing"); err == nil {
		t.Error("probe of a 404 passed")
	}
}

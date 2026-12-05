package cli_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestMergeVetoCLI(t *testing.T) {
	for _, args := range [][]string{{"merge", "veto", "I1.1", "--reason", "Please revise"}, {"merge", "veto", "--reason", "Please revise", "I1.1"}, {"merge", "veto", "--clear", "I1.1"}, {"merge", "veto", "I1.1", "--clear"}} {
		t.Run(args[2], func(t *testing.T) {
			env := newEnv(t)
			var path string
			var body map[string]string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path = r.URL.Path
				data, _ := io.ReadAll(r.Body)
				if len(data) > 0 && string(data) != "null" {
					if err := json.Unmarshal(data, &body); err != nil {
						t.Fatal(err)
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"events":[]}`))
			}))
			defer server.Close()
			env.url = server.URL
			env.http = server.Client()
			output, code := env.run("pat", args...)
			if code != 0 {
				t.Fatal(output, code)
			}
			clear := false
			for _, arg := range args {
				clear = clear || arg == "--clear"
			}
			want := "/v1/slices/I1.1/auto-merge/veto"
			if clear {
				want += "/clear"
			} else if !reflect.DeepEqual(body, map[string]string{"reason": "Please revise"}) {
				t.Fatal(body)
			}
			if path != want {
				t.Fatal(path, want)
			}
		})
	}
	for _, args := range [][]string{{"merge", "veto", "--clear", "I1.1", "--reason", ""}, {"merge", "veto", "I1.1", "--reason", "", "--reason", "text"}, {"merge"}, {"merge", "veto"}, {"merge", "veto", "I1.1"}, {"merge", "veto", "--clear", "I1.1", "--reason", "no"}, {"merge", "veto", "I1.1", "I1.2", "--reason", "no"}, {"merge", "veto", "--reason"}} {
		if output, code := newEnv(t).run("pat", args...); code != 2 {
			t.Fatal(args, output, code)
		}
	}
}

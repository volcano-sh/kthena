/*
Copyright The Volcano Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// tokenizer-renderer-stub stands in for `vllm launch render` in the tokenizer
// E2E image, so the suite does not need the multi-GB vLLM CPU image or model
// downloads. It accepts the arguments the tokenizer service appends
// (<source> --served-model-name <name> --host <host> --port <port>) and
// returns one token per whitespace-separated word of the prompt or messages.
package main

import (
	"encoding/json"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
)

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: tokenizer-renderer-stub <source> [flags]")
	}
	host := flag.String("host", "127.0.0.1", "listen host")
	port := flag.String("port", "8200", "listen port")
	flag.String("served-model-name", "", "served model name (ignored)")
	// os.Args[1] is the model source, which the stub does not load.
	_ = flag.CommandLine.Parse(os.Args[2:])

	http.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	http.HandleFunc("/tokenize", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Prompt   string `json:"prompt"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		text := req.Prompt
		for _, m := range req.Messages {
			text += " " + m.Content
		}
		tokens := make([]int, len(strings.Fields(text)))
		for i := range tokens {
			tokens[i] = i + 1
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"count":         len(tokens),
			"max_model_len": 4096,
			"tokens":        tokens,
		})
	})
	log.Fatal(http.ListenAndServe(net.JoinHostPort(*host, *port), nil))
}

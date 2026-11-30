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

package router

import (
	"regexp"
	"strings"
	"sync"

	"k8s.io/klog/v2"

	"github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
)

// rewriteRegexCache holds compiled uriRegexRewrite patterns, keyed by pattern.
// Patterns come from ModelRoute objects, so the set stays small.
var rewriteRegexCache sync.Map

type compiledRewriteRegex struct {
	re  *regexp.Regexp
	err error
}

func compileRewriteRegex(pattern string) (*regexp.Regexp, error) {
	if v, ok := rewriteRegexCache.Load(pattern); ok {
		c := v.(*compiledRewriteRegex)
		return c.re, c.err
	}
	re, err := regexp.Compile(pattern)
	v, _ := rewriteRegexCache.LoadOrStore(pattern, &compiledRewriteRegex{re: re, err: err})
	c := v.(*compiledRewriteRegex)
	return c.re, c.err
}

// rewriteModelRoutePath returns the path to send upstream for a request whose
// path is path and that matched rule. It returns path unchanged when the rule
// has no rewrite or the rewrite cannot be applied.
func rewriteModelRoutePath(rule *v1alpha1.Rule, path string) string {
	if rule == nil || rule.Rewrite == nil {
		return path
	}
	rw := rule.Rewrite
	switch {
	case rw.URI != nil:
		var uri *v1alpha1.StringMatch
		if rule.ModelMatch != nil {
			uri = rule.ModelMatch.Uri
		}
		switch {
		case uri == nil || (uri.Exact == nil && uri.Prefix == nil && uri.Regex == nil):
			// No uri match, or an empty one, behaves as a prefix match on "/".
			return replacePathPrefix(path, "/", *rw.URI)
		case uri.Prefix != nil:
			return replacePathPrefix(path, *uri.Prefix, *rw.URI)
		default:
			// Exact and regex matches replace the whole path.
			return *rw.URI
		}
	case rw.URIRegexRewrite != nil:
		re, err := compileRewriteRegex(rw.URIRegexRewrite.Match)
		if err != nil {
			klog.Warningf("invalid uriRegexRewrite match %q, forwarding the original path: %v", rw.URIRegexRewrite.Match, err)
			return path
		}
		newPath := re.ReplaceAllString(path, istioRewriteToGoTemplate(rw.URIRegexRewrite.Rewrite))
		if !strings.HasPrefix(newPath, "/") {
			newPath = "/" + newPath
		}
		return newPath
	}
	return path
}

// replacePathPrefix replaces prefix at the start of path with replacement
// without producing "//" or gluing two path segments together.
func replacePathPrefix(path, prefix, replacement string) string {
	if !strings.HasPrefix(path, prefix) {
		return path
	}
	remainder := strings.TrimPrefix(path, prefix)
	switch {
	case strings.HasSuffix(replacement, "/") && strings.HasPrefix(remainder, "/"):
		remainder = strings.TrimPrefix(remainder, "/")
	case remainder != "" && strings.HasSuffix(prefix, "/") &&
		!strings.HasSuffix(replacement, "/") && !strings.HasPrefix(remainder, "/"):
		// The matched prefix ended on a separator; keep one between the parts.
		remainder = "/" + remainder
	}
	newPath := replacement + remainder
	if !strings.HasPrefix(newPath, "/") {
		newPath = "/" + newPath
	}
	return newPath
}

// istioRewriteToGoTemplate converts an Istio uriRegexRewrite replacement, which
// refers to capture groups as \1 to \9, into a regexp.Expand template. A literal
// "$" is escaped and "\\" stands for one backslash.
func istioRewriteToGoTemplate(rewrite string) string {
	var b strings.Builder
	for i := 0; i < len(rewrite); i++ {
		ch := rewrite[i]
		switch {
		case ch == '$':
			b.WriteString("$$")
		case ch == '\\' && i+1 < len(rewrite) && rewrite[i+1] >= '0' && rewrite[i+1] <= '9':
			b.WriteString("${")
			b.WriteByte(rewrite[i+1])
			b.WriteString("}")
			i++
		case ch == '\\' && i+1 < len(rewrite) && rewrite[i+1] == '\\':
			b.WriteByte('\\')
			i++
		default:
			b.WriteByte(ch)
		}
	}
	return b.String()
}

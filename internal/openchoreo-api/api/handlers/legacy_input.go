// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"

	"github.com/openchoreo/openchoreo/internal/legacyinput"
)

// maxLegacyInputBodySize caps the request bodies LegacyInputMiddleware reads. Larger ones are
// passed on untranslated.
const maxLegacyInputBodySize = 8 << 20

var legacyMarker = []byte("openchoreo.dev")

// LegacyInputMiddleware translates request bodies written for OpenChoreo: an openchoreo.dev
// apiVersion and openchoreo.dev label and annotation keys become their openriti.dev form. Each
// translation is reported to the client in a Warning header.
func LegacyInputMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !translatable(r) {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxLegacyInputBodySize+1))
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "failed to read request body", http.StatusBadRequest)
			}
			return
		}
		if len(body) <= maxLegacyInputBodySize && bytes.Contains(body, legacyMarker) {
			if translated, warnings := translateBody(body); len(warnings) > 0 {
				body = translated
				for _, warning := range warnings {
					w.Header().Add("Warning", "299 - "+strconv.Quote(warning))
				}
			}
		}
		r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), r.Body))
		r.ContentLength = -1
		if len(body) <= maxLegacyInputBodySize {
			r.ContentLength = int64(len(body))
		}
		next.ServeHTTP(w, r)
	})
}

func translatable(r *http.Request) bool {
	if r.Body == nil || r.URL.Path == "/api/v1alpha1/autobuild" {
		return false
	}
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
	default:
		return false
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && (mediaType == "application/json" || mediaType == "application/merge-patch+json")
}

// translateBody translates a JSON object body, and returns it with the warnings. A body that is
// not a JSON object, or has nothing to translate, comes back unchanged without warnings.
func translateBody(body []byte) ([]byte, []string) {
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil {
		return body, nil
	}
	warnings := legacyinput.Translate(obj)
	if len(warnings) == 0 {
		return body, nil
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return body, nil
	}
	for i, warning := range warnings {
		warnings[i] = fmt.Sprintf("OpenChoreo input translated to OpenRiti: %s", warning)
	}
	return out, warnings
}

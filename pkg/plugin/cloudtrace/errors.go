// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cloudtrace

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"google.golang.org/grpc/status"
)

const (
	// HTMLErrorMessage is returned when an upstream error contains an HTML response.
	HTMLErrorMessage = "The server returned an HTML error page instead of a valid API response. " +
		"If you have configured a Universe Domain, please verify it is correct."
	// AuthErrorMessage is returned when an upstream error originates from credential
	// fetching or impersonation, avoiding raw OAuth/IAM response bodies.
	AuthErrorMessage = "failed to authenticate with the configured credentials"
)

// ValidationError represents a local configuration or query-input validation
// error whose message is safe to return to callers.
type ValidationError struct {
	msg string
}

func (e *ValidationError) Error() string {
	return e.msg
}

func newValidationError(format string, args ...any) error {
	return &ValidationError{msg: fmt.Sprintf(format, args...)}
}

// htmlLikePattern matches error strings that contain HTML responses. It targets
// specific HTML signatures to avoid false positives from Go error messages that
// contain angle-bracket notation (e.g. <nil> from ASN.1/x509 parsing).
var htmlLikePattern = regexp.MustCompile(`(?i)<html[\s>]|<!doctype\s+html|text/html`)

// grpcStatusError is implemented by gRPC status errors and by the
// apierror.APIError that the Cloud client libraries wrap them in.
type grpcStatusError interface {
	error
	GRPCStatus() *status.Status
}

func isAuthErrorText(desc string) bool {
	lower := strings.ToLower(desc)
	for _, needle := range []string{
		"per-rpc creds",
		"oauth2:",
		"cannot fetch token",
		"impersonate:",
		"credentials:",
		"metadata:",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isTransportErrorText(desc string) bool {
	return strings.HasPrefix(desc, "transport:") ||
		strings.Contains(desc, `desc = "transport:`) ||
		strings.Contains(desc, "unexpected HTTP status code")
}

// SanitizeError reduces an error to a form safe to log and return to callers
// without leaking raw upstream response bodies (such as OAuth2/IAMCredentials
// error payloads, HTML pages, internal transport details, or gRPC DebugInfo):
//   - Local ValidationErrors are returned verbatim.
//   - Genuine gRPC status errors are reduced to their status code and message
//     (dropping outer wrapper text and status details).
//   - HTML responses map to HTMLErrorMessage.
//   - Credential/auth errors inside gRPC statuses map to AuthErrorMessage.
//   - Transport errors and all other non-gRPC errors map to fallback.
func SanitizeError(err error, fallback string) string {
	if err == nil {
		return ""
	}
	var ve *ValidationError
	if errors.As(err, &ve) {
		return ve.msg
	}
	var se grpcStatusError
	if !errors.As(err, &se) {
		if htmlLikePattern.MatchString(err.Error()) {
			return HTMLErrorMessage
		}
		return fallback
	}
	st := se.GRPCStatus()
	if st == nil {
		return fallback
	}
	desc := st.Message()
	if htmlLikePattern.MatchString(desc) {
		return HTMLErrorMessage
	}
	if isAuthErrorText(desc) {
		return AuthErrorMessage
	}
	if isTransportErrorText(desc) {
		return fallback
	}
	return fmt.Sprintf("rpc error: code = %s desc = %s", st.Code(), desc)
}

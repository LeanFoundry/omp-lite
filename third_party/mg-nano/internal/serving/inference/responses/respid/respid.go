// Package respid encodes the response ids POST /v1/responses
// hands out.
//
// An id is the unpadded base64url encoding of
// "mg:resp:v1:<deployment id>:<upstream id>": the id the provider gave the
// response, tied to the deployment that produced it. The version prefix is
// inside the encoding, so an id of any other scheme does not decode.
package respid

import (
	"encoding/base64"
)

// prefix starts the plaintext of every id.
const prefix = "mg:resp:v1:"

// Encode returns the client id of the provider response upstreamID served by
// the deployment deploymentID. The deployment id must not contain ':'.
func Encode(deploymentID, upstreamID string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(prefix + deploymentID + ":" + upstreamID))
}

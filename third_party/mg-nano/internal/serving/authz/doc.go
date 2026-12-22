// Package authz decides whether a request on one of the inference routes may
// run: the caller must present the master key.
//
// Admission has two steps. Checker.Authenticate checks the credential
// (Authorization Bearer, x-api-key or api-key) against the master key
// (settings.Version.MasterKey), the only credential there is, and returns an
// *Auth or a *Denial. Auth.Limit returns an *Admission, which the caller
// finishes exactly once with Admission.Finish when the request ends. There
// are no budgets, rate limits or model access lists, so Limit and Finish
// do nothing.
//
// A *Denial carries the HTTP status, the machine code (Code* constants) and
// the client message.
package authz

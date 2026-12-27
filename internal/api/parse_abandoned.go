package api

import "net/http"

// statusClientClosedRequest is nginx's convention for a request whose client
// left before the reply.
const statusClientClosedRequest = 499

// forRequest returns a copy of a whose store stops looking words up once r's
// client has gone. Use it only in handlers that do not write: see
// store.ForRequest.
func (a *API) forRequest(r *http.Request) *API {
	view := *a
	view.store = a.store.ForRequest(r.Context())
	return &view
}

// stopIfAbandoned reports whether r's client has gone, in which case the
// caller must return: results from the request's store may be incomplete.
// Usually nobody is left to read the reply. A client that closed only its
// sending side gets an explicit failure rather than an empty 200.
func stopIfAbandoned(w http.ResponseWriter, r *http.Request) bool {
	if r.Context().Err() == nil {
		return false
	}
	http.Error(w, "Client closed request", statusClientClosedRequest)
	return true
}

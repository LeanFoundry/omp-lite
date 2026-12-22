// Command linkcheck uses only New and Transport. TestTransportLinksOnlyTheRequestPath
// checks which code it links.
package main

import (
	"net/http"

	mgnano "github.com/LeanFoundry/mg-nano"
)

func main() {
	g, err := mgnano.New(mgnano.Config{Models: []mgnano.Model{{Name: "m", Provider: "openai", Model: "m", APIKey: "k"}}})
	if err != nil {
		panic(err)
	}
	resp, err := (&http.Client{Transport: g.Transport()}).Get("http://mg-nano/v1/models")
	if err == nil {
		resp.Body.Close()
	}
}

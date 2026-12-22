package native

import (
	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
)

// buildBody returns the provider body: the deployment's model first, then
// the client's members in the order it sent them, then the deployment's
// request defaults for members the client did not set, then the
// deployment's extra_body on top. previous_response_id is never forwarded:
// the gateway keeps no conversation state, and an empty or null value is
// the same as none.
//
// Deployment params that configure the connection (openaicompat.ConnectionParams)
// are not request fields and are left out. params.system_messages rewrites the
// system messages of the input before params.drop_params applies.
func buildBody(client openaicompat.Object, params map[string]any, t openaicompat.Target) (openaicompat.Object, error) {
	defaults := make(map[string]any, len(params))
	for k, v := range params {
		if !openaicompat.ConnectionParams[k] {
			defaults[k] = v
		}
	}
	merged, err := openaicompat.MergeDeployment(client, defaults)
	if err != nil {
		return nil, err
	}
	merged.Delete("previous_response_id")
	body := make(openaicompat.Object, 0, len(merged)+1)
	body = append(body, openaicompat.F("model", t.Model))
	body = append(body, merged...)
	openaicompat.MergeExtraBody(&body, t.ExtraBody)
	openaicompat.FlattenFunctionToolChoice(&body)
	openaicompat.TransformResponsesBody(&body, t)
	openaicompat.RewriteSystemMessages(&body, t)
	openaicompat.DropParams(&body, t)
	return body, nil
}

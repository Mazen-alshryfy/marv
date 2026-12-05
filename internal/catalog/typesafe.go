package catalog

import (
	"encoding/json"
	"errors"
)

// parseTypeSafeModelsResponse reads TypeSafe's GET /v1/models, which lists models and
// aliases as {"models":[{"name","description","release_date"}]} (not OpenAI's
// {"data":[{"id"}]}) and is not paginated. A body without a `models` array is an error
// rather than an empty list, so a server that is not TypeSafe is reported, not silently
// read as having no models.
func parseTypeSafeModelsResponse(body []byte) (models map[string]*discoveredModel, hasMore bool, lastID string, err error) {
	var envelope struct {
		Models *[]struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			ReleaseDate string `json:"release_date"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, false, "", err
	}
	if envelope.Models == nil {
		return nil, false, "", errors.New("no `models` array in the response (is this a TypeSafe server?)")
	}
	out := make(map[string]*discoveredModel, len(*envelope.Models))
	for _, m := range *envelope.Models {
		if m.Name == "" {
			continue
		}
		out[m.Name] = &discoveredModel{upstreamID: m.Name, description: m.Description, releaseDate: m.ReleaseDate}
	}
	return out, false, "", nil
}

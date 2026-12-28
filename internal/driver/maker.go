package driver

import "strings"

// ProviderModelMaker is who made a model named "provider/model", the spelling a
// runtime's provider catalogue uses (muster #997): the provider, except for a
// reseller, whose ids say whose model it sells — "provider/maker/model" — where
// it is the middle part. A leading "~" is not part of a maker's name.
//
// An id with more parts than that is a provider's own path, not a maker's name,
// so its maker is the provider. "" means the id is not in this spelling.
func ProviderModelMaker(id string) string {
	parts := strings.Split(id, "/")
	if len(parts) < 2 || parts[len(parts)-1] == "" {
		return ""
	}
	maker := parts[0]
	if len(parts) == 3 {
		maker = parts[1]
	}
	return strings.TrimPrefix(maker, "~")
}

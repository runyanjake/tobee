package users

import "github.com/runyanjake/tobee/internal/store"

type Feature struct {
	Key         string
	Name        string
	Description string
	// Default is seeded for new users and used when a user has no row for the key.
	Default bool
	// Available false means "Coming soon": the feature can't be enabled.
	Available bool
}

// A feature key equals its connector's name; the precheck maps one to the other.
var Features = []Feature{
	{Key: "discord", Name: "Discord", Description: "Talk to tobee in Discord DMs and the channels you choose.", Default: true, Available: true},
	{Key: "email", Name: "Email", Description: "Talk to tobee by email.", Default: false, Available: false},
}

func FeatureByKey(key string) (Feature, bool) {
	for _, f := range Features {
		if f.Key == key {
			return f, true
		}
	}
	return Feature{}, false
}

func FeatureDefaults() map[string]bool {
	out := make(map[string]bool, len(Features))
	for _, f := range Features {
		out[f.Key] = f.Default
	}
	return out
}

func Enabled(u store.User, key string) bool {
	f, ok := FeatureByKey(key)
	if !ok {
		return false
	}
	if on, ok := u.Features[key]; ok {
		return on
	}
	return f.Default
}

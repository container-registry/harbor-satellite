package policy

import (
	"path"
	"strings"
)

// MatchPattern reports whether imageRef matches pattern.
// '*' stays within one '/' segment; '**' matches zero or more segments.
// A pattern without ':tag' matches any tag or digest in a matching repo.
func MatchPattern(pattern, imageRef string) (bool, error) {
	patternRepo, patternTag := splitImageRef(pattern)
	refRepo, refTag := splitImageRef(imageRef)

	matchedRepo, err := matchSegments(strings.Split(patternRepo, "/"), strings.Split(refRepo, "/"))
	if err != nil || !matchedRepo {
		return false, err
	}
	if patternTag == "" {
		return true, nil
	}
	if refTag == "" {
		return false, nil
	}

	return path.Match(patternTag, refTag)
}

func splitImageRef(ref string) (repo, tag string) {
	if at := strings.Index(ref, "@"); at != -1 {
		ref = ref[:at]
	}
	lastSlash := strings.LastIndex(ref, "/")
	lastColon := strings.LastIndex(ref, ":")
	if lastColon > lastSlash {
		return ref[:lastColon], ref[lastColon+1:]
	}

	return ref, ""
}

func matchSegments(patternParts, valueParts []string) (bool, error) {
	if len(patternParts) == 0 {
		return len(valueParts) == 0, nil
	}
	if patternParts[0] == "**" {
		for i := 0; i <= len(valueParts); i++ {
			ok, err := matchSegments(patternParts[1:], valueParts[i:])
			if err != nil {
				return false, err
			}
			if ok {
				return true, nil
			}
		}
		return false, nil
	}
	if len(valueParts) == 0 {
		return false, nil
	}

	ok, err := path.Match(patternParts[0], valueParts[0])
	if err != nil || !ok {
		return false, err
	}

	return matchSegments(patternParts[1:], valueParts[1:])
}

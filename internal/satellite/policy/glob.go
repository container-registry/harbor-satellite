package policy

import (
	"path"
	"strings"
)

// MatchPattern reports whether imageRef matches pattern.
// '*' stays within one '/' segment; '**' matches zero or more segments.
// A pattern without ':tag' or '@digest' matches any tag or digest in a matching repo.
func MatchPattern(pattern, imageRef string) (bool, error) {
	patternRepo, patternTag, patternDigest := splitImageRef(pattern)
	refRepo, refTag, refDigest := splitImageRef(imageRef)

	matchedRepo, err := matchSegments(strings.Split(patternRepo, "/"), strings.Split(refRepo, "/"))
	if err != nil || !matchedRepo {
		return false, err
	}
	if patternTag != "" {
		if refTag == "" {
			return false, nil
		}
		ok, err := path.Match(patternTag, refTag)
		if err != nil || !ok {
			return false, err
		}
	}
	if patternDigest != "" {
		if refDigest == "" {
			return false, nil
		}
		return path.Match(patternDigest, refDigest)
	}

	return true, nil
}

func splitImageRef(ref string) (repo, tag, digest string) {
	if at := strings.Index(ref, "@"); at != -1 {
		digest = ref[at+1:]
		ref = ref[:at]
	}
	lastSlash := strings.LastIndex(ref, "/")
	lastColon := strings.LastIndex(ref, ":")
	if lastColon > lastSlash {
		return ref[:lastColon], ref[lastColon+1:], digest
	}

	return ref, "", digest
}

func matchSegments(patternParts, valueParts []string) (bool, error) {
	pLen, vLen := len(patternParts), len(valueParts)
	prev := make([]bool, vLen+1)
	prev[0] = true

	for i := range pLen {
		curr := make([]bool, vLen+1)
		if patternParts[i] == "**" {
			curr[0] = prev[0]
			for j := 1; j <= vLen; j++ {
				curr[j] = prev[j] || curr[j-1]
			}
			prev = curr
			continue
		}
		if _, err := path.Match(patternParts[i], ""); err != nil {
			return false, err
		}
		for j := 1; j <= vLen; j++ {
			if !prev[j-1] {
				continue
			}
			ok, err := path.Match(patternParts[i], valueParts[j-1])
			if err != nil {
				return false, err
			}
			curr[j] = ok
		}
		prev = curr
	}

	return prev[vLen], nil
}

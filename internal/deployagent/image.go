package deployagent

import (
	"fmt"
	"regexp"
	"strings"
)

var imageReference = regexp.MustCompile(`^` +
	`(?:[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?)*(?::[0-9]+)?/)?` +
	`[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*` +
	`(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?` +
	`(?:@sha256:[0-9a-f]{64})?$`)

func validImage(ref string) bool {
	return ref != "" && imageReference.MatchString(ref)
}

type image struct {
	repository string
	tag        string
	digest     string
}

func parseImage(ref string) image {
	name, digest, _ := strings.Cut(ref, "@")
	tag := ""
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name, tag = name[:i], name[i+1:]
	}
	return image{repository: normalizeRepository(name), tag: tag, digest: digest}
}

func normalizeRepository(name string) string {
	domain, path, ok := strings.Cut(name, "/")
	if !ok || (!strings.ContainsAny(domain, ".:") && domain != "localhost") {
		domain, path = "docker.io", name
	}
	domain = strings.ToLower(domain)
	if domain == "index.docker.io" {
		domain = "docker.io"
	}
	if domain == "docker.io" && !strings.Contains(path, "/") {
		path = "library/" + path
	}
	return domain + "/" + path
}

func validRepository(ref string) bool {
	img := parseImage(ref)
	return validImage(ref) && img.tag == "" && img.digest == ""
}

func imageAllowed(app App, ref string) error {
	img := parseImage(ref)
	switch {
	case img.repository != parseImage(app.ImageRepository).repository:
		return fmt.Errorf("%s is not in %s", ref, app.ImageRepository)
	case img.tag == "" && img.digest == "":
		return fmt.Errorf("%s has no tag or digest", ref)
	case app.RequireDigest && img.digest == "":
		return fmt.Errorf("%s has no digest and require_digest is set", ref)
	}
	return nil
}

package state

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func TestReproduce580MovedTag(t *testing.T) {
	server := httptest.NewServer(registry.New())
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	tag, err := name.NewTag(host+"/library/example:latest", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	configA, err := empty.Image.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	configA.Config.Labels = map[string]string{"version": "A"}
	first, err := mutate.ConfigFile(empty.Image, configA)
	if err != nil {
		t.Fatal(err)
	}
	configB, err := empty.Image.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	configB.Config.Labels = map[string]string{"version": "B"}
	second, err := mutate.ConfigFile(empty.Image, configB)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(tag, first); err != nil {
		t.Fatal(err)
	}
	wanted, err := first.Digest()
	if err != nil {
		t.Fatal(err)
	}
	expectedConfig, err := first.ConfigName()
	if err != nil {
		t.Fatal(err)
	}
	secondConfig, err := second.ConfigName()
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(tag, second); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	entity := Entity{Repository: "library", Name: "example", Tag: "latest", Digest: wanted.String()}
	deliverer := NewDirectDeliverer(dir, "", "", host, true)
	if err := deliverer.Deliver(testContext(), []Entity{entity}); err != nil {
		t.Fatal(err)
	}
	delivered, err := tarball.ImageFromPath(filepath.Join(dir, tarballFilename(entity)), &tag)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := delivered.ConfigName()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("desired manifest=%s; expected A config=%s; B config=%s; delivered config=%s", wanted, expectedConfig, secondConfig, actual)
	if actual != expectedConfig {
		t.Fatalf("delivered image differs from desired image A")
	}
}

func TestDirectDelivery580Cases(t *testing.T) {
	server := httptest.NewServer(registry.New())
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	tag, err := name.NewTag(host+"/library/example:latest", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := empty.Image.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Config.Labels = map[string]string{"version": "available"}
	img, err := mutate.ConfigFile(empty.Image, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(tag, img); err != nil {
		t.Fatal(err)
	}
	want, err := img.ConfigName()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("tag only", func(t *testing.T) {
		dir := t.TempDir()
		entity := Entity{Repository: "library", Name: "example", Tag: "latest"}
		d := NewDirectDeliverer(dir, "", "", host, true)
		if err := d.Deliver(testContext(), []Entity{entity}); err != nil {
			t.Fatal(err)
		}
		got, err := tarball.ImageFromPath(filepath.Join(dir, tarballFilename(entity)), &tag)
		if err != nil {
			t.Fatal(err)
		}
		gotConfig, err := got.ConfigName()
		if err != nil || gotConfig != want {
			t.Fatalf("config=%s, want=%s, err=%v", gotConfig, want, err)
		}
	})

	t.Run("missing digest does not fall back and other images succeed", func(t *testing.T) {
		dir := t.TempDir()
		bad := Entity{Repository: "library", Name: "example", Tag: "latest", Digest: "sha256:" + strings.Repeat("0", 64)}
		good := Entity{Repository: "library", Name: "example", Tag: "latest-good"}
		goodTag, err := name.NewTag(host+"/library/example:latest-good", name.Insecure)
		if err != nil {
			t.Fatal(err)
		}
		if err := remote.Write(goodTag, img); err != nil {
			t.Fatal(err)
		}
		d := NewDirectDeliverer(dir, "", "", host, true)
		if err := d.Deliver(testContext(), []Entity{bad, good}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, tarballFilename(bad))); !os.IsNotExist(err) {
			t.Fatalf("unexpected bad archive: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, tarballFilename(good))); err != nil {
			t.Fatal(err)
		}
		if _, ok := d.loadDigestMap()[tarballFilename(bad)]; ok {
			t.Fatal("missing digest recorded as successful")
		}
	})

	t.Run("pinned multi-platform index", func(t *testing.T) {
		index := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}})
		if err := remote.WriteIndex(tag, index); err != nil {
			t.Fatal(err)
		}
		digest, err := index.Digest()
		if err != nil {
			t.Fatal(err)
		}
		if err := remote.Write(tag, empty.Image); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		entity := Entity{Repository: "library", Name: "example", Tag: "latest", Digest: digest.String()}
		d := NewDirectDeliverer(dir, "", "", host, true)
		if err := d.Deliver(testContext(), []Entity{entity}); err != nil {
			t.Fatal(err)
		}
		got, err := tarball.ImageFromPath(filepath.Join(dir, tarballFilename(entity)), &tag)
		if err != nil {
			t.Fatal(err)
		}
		gotConfig, err := got.ConfigName()
		if err != nil || gotConfig != want {
			t.Fatalf("config=%s, want=%s, err=%v", gotConfig, want, err)
		}
	})

	t.Run("existing incorrect archive remains skipped", func(t *testing.T) {
		dir := t.TempDir()
		digest, err := empty.Image.Digest()
		if err != nil {
			t.Fatal(err)
		}
		entity := Entity{Repository: "library", Name: "example", Tag: "latest", Digest: digest.String()}
		path := filepath.Join(dir, tarballFilename(entity))
		if err := tarball.WriteToFile(path, tag, img); err != nil {
			t.Fatal(err)
		}
		d := NewDirectDeliverer(dir, "", "", host, true)
		if err := d.saveDigestMap(map[string]string{tarballFilename(entity): digest.String()}); err != nil {
			t.Fatal(err)
		}
		if err := d.Deliver(testContext(), []Entity{entity}); err != nil {
			t.Fatal(err)
		}
		got, err := tarball.ImageFromPath(path, &tag)
		if err != nil {
			t.Fatal(err)
		}
		gotConfig, err := got.ConfigName()
		if err != nil || gotConfig != want {
			t.Fatalf("expected old archive to remain, config=%s err=%v", gotConfig, err)
		}
	})
}

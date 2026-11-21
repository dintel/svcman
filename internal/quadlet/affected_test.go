package quadlet

import (
	"slices"
	"testing"
)

func affectedTree() Tree {
	return Tree{
		"container.d/10-common.conf":        []byte("[Container]\nLabel=a=b\n"),
		"web/nginx.container":               []byte(ctr),
		"web/nginx-exporter.container":      []byte(ctr),
		"web/nginx.container.d/10.conf":     []byte("[Container]\nMemory=1G\n"),
		"web/nginx-.container.d/20.conf":    []byte("[Container]\nLabel=x=y\n"),
		"web/conf/nginx.conf":               []byte("server {}\n"),
		"web/conf/sites/default.conf":       []byte("x\n"),
		"db/postgres.container":             []byte("[Container]\nImage=pg\nServiceName=pg\n"),
		"db/pgdata.volume":                  []byte("[Volume]\n"),
		"db/volume.d/opts.conf":             []byte("[Volume]\n"),
		"backend.network":                   []byte("[Network]\n"),
		"kube/app.kube":                     []byte("[Kube]\nYaml=app.yaml\n"),
		"kube/app.yaml":                     []byte("kind: Pod\n"),
		".svcman-allow-empty":               nil,
		"docs/README.md":                    []byte("hi\n"),
		"web/nginx.container.d/readme.txt":  []byte("notes\n"),
		"other/deep/nested/Containerfile":   []byte("FROM x\n"),
		"other/deep/nested/build.build":     []byte("[Build]\nImageTag=x\n"),
		"other/deep/nested/more/script.sh":  []byte("#!/bin/sh\n"),
		"other/deep/nested/more/x/data.txt": []byte("d\n"),
	}
}

func TestAffectedUnits(t *testing.T) {
	tree := affectedTree()
	allContainers := []string{"app.service", "nginx-exporter.service", "nginx.service", "pg.service"}
	tests := []struct {
		name  string
		paths []string
		want  []string
		warn  int
	}{
		{"quadlet file", []string{"web/nginx.container"}, []string{"nginx.service"}, 0},
		{"quadlet with ServiceName", []string{"db/postgres.container"}, []string{"pg.service"}, 0},
		{"volume", []string{"db/pgdata.volume"}, []string{"pgdata-volume.service"}, 0},
		{"removed quadlet file", []string{"web/gone.container"}, []string{}, 0},
		{"per-unit drop-in", []string{"web/nginx.container.d/10.conf"}, []string{"nginx.service"}, 0},
		{"removed per-unit drop-in", []string{"web/nginx.container.d/99-old.conf"}, []string{"nginx.service"}, 0},
		{"per-unit drop-in in other dir", []string{"elsewhere/postgres.container.d/x.conf"}, []string{"pg.service"}, 0},
		{"prefix drop-in", []string{"web/nginx-.container.d/20.conf"}, []string{"nginx-exporter.service"}, 0},
		{"removed prefix drop-in", []string{"nginx-.container.d/old.conf"}, []string{"nginx-exporter.service"}, 0},
		{"type-wide drop-in", []string{"container.d/10-common.conf"}, []string{"nginx-exporter.service", "nginx.service", "pg.service"}, 0},
		{"removed type-wide drop-in", []string{"web/container.d/gone.conf"}, []string{"nginx-exporter.service", "nginx.service", "pg.service"}, 0},
		{"kube type drop-in", []string{"kube.d/x.conf"}, []string{"app.service"}, 0},
		{"volume type drop-in", []string{"db/volume.d/opts.conf"}, []string{"pgdata-volume.service"}, 0},
		{"support file in own dir", []string{"kube/app.yaml"}, []string{"app.service"}, 0},
		{"nested support file", []string{"web/conf/nginx.conf"}, []string{"nginx-exporter.service", "nginx.service"}, 0},
		{"deeply nested support file", []string{"web/conf/sites/default.conf"}, []string{"nginx-exporter.service", "nginx.service"}, 0},
		{"removed support file", []string{"web/conf/old.conf"}, []string{"nginx-exporter.service", "nginx.service"}, 0},
		{"support file in removed dir", []string{"db/init/gone.sql"}, []string{"pg.service", "pgdata-volume.service"}, 0},
		{"non-conf file in drop-in dir", []string{"web/nginx.container.d/readme.txt"}, []string{"nginx-exporter.service", "nginx.service"}, 0},
		{"support file falls back to root", []string{"docs/README.md"}, []string{"backend-network.service"}, 0},
		{"nested build dir", []string{"other/deep/nested/more/x/data.txt"}, []string{"build-build.service"}, 0},
		{"marker", []string{".svcman-allow-empty"}, []string{}, 0},
		{"none", nil, []string{}, 0},
		{"union and dedup", []string{"web/nginx.container", "web/conf/nginx.conf", "kube/app.kube", "db/postgres.container"},
			[]string{"app.service", "nginx-exporter.service", "nginx.service", "pg.service"}, 0},
		{"all containers", []string{"container.d/x.conf", "kube/app.yaml"}, allContainers, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, warns := AffectedUnits(tt.paths, Validate(tree))
			if !slices.Equal(got, tt.want) {
				t.Errorf("units = %v, want %v", got, tt.want)
			}
			if len(warns) != tt.warn {
				t.Errorf("warnings = %v, want %d", warns, tt.warn)
			}
		})
	}
}

func TestAffectedUnitsSupportWithoutQuadletDir(t *testing.T) {
	tree := Tree{
		"web/nginx.container": []byte(ctr),
		"docs/README.md":      []byte("hi\n"),
	}
	got, warns := AffectedUnits([]string{"docs/README.md", "top.txt", "web/x.conf"}, Validate(tree))
	if want := []string{"nginx.service"}; !slices.Equal(got, want) {
		t.Errorf("units = %v, want %v", got, want)
	}
	if len(warns) != 2 || warns[0].File != "docs/README.md" || warns[1].File != "top.txt" {
		t.Errorf("warnings = %v", warns)
	}
}

func TestAffectedUnitsPrefixNotOwnBase(t *testing.T) {
	// foo-.container.d applies to foo-bar.container but not to foo.container
	tree := Tree{
		"foo.container":     []byte(ctr),
		"foo-bar.container": []byte(ctr),
	}
	got, _ := AffectedUnits([]string{"foo-.container.d/x.conf"}, Validate(tree))
	if want := []string{"foo-bar.service"}; !slices.Equal(got, want) {
		t.Errorf("units = %v, want %v", got, want)
	}
}

func TestAffectedUnitsEmptyTree(t *testing.T) {
	got, warns := AffectedUnits([]string{"a.container", "container.d/x.conf", "x.yaml"}, Validate(Tree{}))
	if len(got) != 0 {
		t.Errorf("units = %v, want none", got)
	}
	if len(warns) != 1 || warns[0].File != "x.yaml" {
		t.Errorf("warnings = %v", warns)
	}
}

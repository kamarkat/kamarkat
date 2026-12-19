package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func main() {
	baseTar := flag.String("base", "", "Path to base image docker/oci tarball")
	layerTar := flag.String("layer", "", "Path to layer tarball")
	outTar := flag.String("out", "", "Output docker tarball path")
	tagStr := flag.String("tag", "", "Image repo:tag")
	entrypoint := flag.String("entrypoint", "", "Comma-separated entrypoint")
	envs := flag.String("env", "", "Comma-separated KEY=VAL env entries")
	flag.Parse()

	if *baseTar == "" || *outTar == "" || *tagStr == "" {
		log.Fatal("-base, -out, and -tag are required")
	}
	baseTag, err := tarball.ImageFromPath(*baseTar, nil)
	if err != nil {
		log.Fatalf("load base %s: %v", *baseTar, err)
	}
	var img v1.Image = baseTag
	if *layerTar != "" {
		layer, err := tarball.LayerFromFile(*layerTar)
		if err != nil {
			log.Fatalf("load layer %s: %v", *layerTar, err)
		}
		img, err = mutate.AppendLayers(img, layer)
		if err != nil {
			log.Fatalf("append layer: %v", err)
		}
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		log.Fatalf("config file: %v", err)
	}
	cfg = cfg.DeepCopy()
	if *entrypoint != "" {
		cfg.Config.Entrypoint = strings.Split(*entrypoint, ",")
		cfg.Config.Cmd = nil
	}
	if *envs != "" {
		for _, kv := range strings.Split(*envs, ",") {
			kv = strings.TrimSpace(kv)
			if kv != "" {
				cfg.Config.Env = append(cfg.Config.Env, kv)
			}
		}
	}
	img, err = mutate.ConfigFile(img, cfg)
	if err != nil {
		log.Fatalf("mutate config: %v", err)
	}
	ref, err := name.ParseReference(*tagStr)
	if err != nil {
		log.Fatalf("parse tag %q: %v", *tagStr, err)
	}
	if err := os.MkdirAll(dirOf(*outTar), 0o755); err != nil {
		log.Fatal(err)
	}
	if err := tarball.WriteToFile(*outTar, ref, img); err != nil {
		log.Fatalf("write %s: %v", *outTar, err)
	}
	fmt.Printf("wrote %s -> %s\n", ref.Name(), *outTar)
}

func dirOf(p string) string {
	idx := strings.LastIndex(p, "/")
	if idx <= 0 {
		return "."
	}
	return p[:idx]
}

// analytics-controller is the analytics capability on a managed cluster
// (ADR-123 §5). One binary, three roles:
//
//	run         the controller, in platform-analytics
//	build       a dbt build Job's entrypoint, in the analytics-dbt image
//	cube-sync   Cube's sidecar, mirroring the serving bundle
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/kamarkat/kamarkat/internal/analyticscontroller"
)

func main() {
	log.SetFlags(log.LUTC | log.Ldate | log.Ltime)
	if len(os.Args) < 2 {
		log.Fatal("usage: analytics-controller run|build|cube-sync [flags]")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var err error
	switch os.Args[1] {
	case "run":
		err = run(ctx, os.Args[2:])
	case "build":
		err = analyticscontroller.RunBuild(ctx)
	case "cube-sync":
		err = cubeSync(ctx, os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q: run, build or cube-sync", os.Args[1])
	}
	if err != nil {
		log.Fatal(err)
	}
}

func clients() (kubernetes.Interface, dynamic.Interface, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, nil, err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	return cs, dyn, err
}

func run(ctx context.Context, args []string) error {
	var c analyticscontroller.Config
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	fs.StringVar(&c.Namespace, "namespace", "", "the controller's namespace (platform-analytics)")
	fs.StringVar(&c.Cluster, "cluster", "", "this managed cluster's name")
	fs.StringVar(&c.Listen, "listen", "", "the HTTP listener, e.g. :8080")
	fs.StringVar(&c.ServiceHost, "service-host", "", "host:port workloads reach the controller at")
	fs.StringVar(&c.DBHost, "db-host", "", "analytics-cnpg's read-write host")
	fs.IntVar(&c.DBPort, "db-port", 0, "analytics-cnpg's port")
	fs.StringVar(&c.SuperuserDir, "superuser-dir", "", "the CNPG superuser's username and password files")
	fs.StringVar(&c.OpenBaoAddr, "openbao-addr", "", "the hub's OpenBao")
	fs.StringVar(&c.OpenBaoCAFile, "openbao-ca-file", "", "an extra CA for OpenBao's certificate (optional)")
	fs.StringVar(&c.OpenBaoTokenFile, "openbao-token-file", "", "the projected token (audience openbao)")
	fs.StringVar(&c.DBTImage, "dbt-image", "", "the analytics-dbt image, by digest")
	fs.StringVar(&c.CubeURL, "cube-url", "", "Cube's Service, http://host:port")
	fs.StringVar(&c.CubeDeployment, "cube-deployment", "", "the Cube API Deployment")
	fs.StringVar(&c.CubeStoreStatefulSet, "cubestore-statefulset", "", "the Cube Store StatefulSet")
	var cube, store int
	fs.IntVar(&cube, "cube-replicas", 0, "Cube API instances while any model set exists")
	fs.IntVar(&store, "cubestore-replicas", 0, "Cube Store pods while any model set exists")
	fs.StringVar(&c.StatusTokenSecret, "status-token-secret", "", "the probe credential's Secret")
	fs.StringVar(&c.CubeServiceAccount, "cube-service-account", "", "Cube's ServiceAccount")
	fs.StringVar(&c.WorkDir, "work-dir", "", "writable scratch")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c.CubeReplicas, c.CubeStoreReplicas = int32(cube), int32(store)
	cs, dyn, err := clients()
	if err != nil {
		return err
	}
	ctrl, err := analyticscontroller.New(ctx, c, cs, dyn)
	if err != nil {
		return err
	}
	return ctrl.Run(ctx)
}

func cubeSync(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("cube-sync", flag.ExitOnError)
	url := fs.String("controller-url", "", "the controller's Service, http://host:port")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cs, _, err := clients()
	if err != nil {
		return err
	}
	return analyticscontroller.RunCubeSync(ctx, *url, cs)
}

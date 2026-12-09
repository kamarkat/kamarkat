package analyticscontroller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/kamarkat/kamarkat/internal/platform/analytics"
)

// A build Job's fixed paths and limits (ADR-123 §5, §6).
const (
	// BuildRunEnv carries the DBTRun (no secret in it) into the Job.
	BuildRunEnv = "ANALYTICS_BUILD_RUN"
	// BuildControllerEnv is the controller's base URL, for the project.
	BuildControllerEnv = "ANALYTICS_CONTROLLER_URL"
	// BuildTokenFile is the Job's projected token (audience analytics-serving).
	BuildTokenFile = "/var/run/kamarkat/analytics/token/token"
	// BuildPasswordFile is the application's dbt password.
	BuildPasswordFile = "/var/run/kamarkat/analytics/dbt/password"
	// BuildWorkDir is the Job's scratch: the project and the dbt profile.
	BuildWorkDir = "/work"
	// buildDeadline bounds one build; buildTTL keeps a finished Job briefly.
	buildDeadline = int64(3600)
	buildTTL      = int32(600)
	// BuildAppLabel names the application on a build Job and its pod.
	BuildAppLabel = "analytics.kamarkat.io/app"
	// terminationLogBytes is the kubelet's termination-message ceiling.
	terminationLogBytes = 4096
)

// DBTServiceAccount is an application's build identity in platform-analytics:
// one per application (ADR-123 §1a), created by its TenantAnalytics.
func DBTServiceAccount(app string) string { return "analytics-dbt-" + app }

// CredentialsSecret holds an application's three passwords in platform-analytics.
func CredentialsSecret(app string) string { return "analytics-" + app + "-credentials" }

// Keys of CredentialsSecret.
const (
	CredentialIngest = "ingest-password"
	CredentialDBT    = "dbt-password"
	CredentialCube   = "cube-password"
)

// JobDBT runs each build as a Kubernetes Job in platform-analytics, as the
// application's dbt ServiceAccount, holding only its dbt password. The Job
// fetches the project the controller prepared, runs analytics.ExecDBT, and
// names a failure in its termination message.
type JobDBT struct {
	Client        kubernetes.Interface
	Namespace     string
	Image         string
	ControllerURL string
	App           string
	// Prepare publishes the run's project for the Job; Done withdraws it.
	Prepare func(app, dir string)
	Done    func(app string)
}

func (j JobDBT) Run(ctx context.Context, r analytics.DBTRun) error {
	jobRun := r
	jobRun.ProjectDir = BuildWorkDir + "/project"
	jobRun.Conn.PasswordFile = BuildPasswordFile
	runJSON, err := json.Marshal(jobRun)
	if err != nil {
		return err
	}
	j.Prepare(j.App, r.ProjectDir)
	defer j.Done(j.App)

	exp := int64(600)
	nonRoot, uid, no := true, int64(65532), false
	backoff, deadline, ttl := int32(0), buildDeadline, buildTTL
	labels := map[string]string{"app.kubernetes.io/name": "analytics-dbt", BuildAppLabel: j.App}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "analytics-build-", Namespace: j.Namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoff, ActiveDeadlineSeconds: &deadline, TTLSecondsAfterFinished: &ttl,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					ServiceAccountName:           DBTServiceAccount(j.App),
					AutomountServiceAccountToken: &no,
					RestartPolicy:                corev1.RestartPolicyNever,
					SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: &nonRoot, RunAsUser: &uid, FSGroup: &uid,
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
					Volumes: []corev1.Volume{
						{Name: "work", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
						{Name: "dbt", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
							SecretName: CredentialsSecret(j.App), DefaultMode: ptr(int32(0o440)),
							Items: []corev1.KeyToPath{{Key: CredentialDBT, Path: "password"}}}}},
						{Name: "token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
							DefaultMode: ptr(int32(0o440)),
							Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
								Audience: analytics.ServingAudience, ExpirationSeconds: &exp, Path: "token"}}}}}},
					},
					Containers: []corev1.Container{{
						Name: "dbt", Image: j.Image,
						Args: []string{"build"},
						Env: []corev1.EnvVar{
							{Name: BuildRunEnv, Value: string(runJSON)},
							{Name: BuildControllerEnv, Value: j.ControllerURL},
						},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "work", MountPath: BuildWorkDir},
							{Name: "dbt", MountPath: "/var/run/kamarkat/analytics/dbt", ReadOnly: true},
							{Name: "token", MountPath: "/var/run/kamarkat/analytics/token", ReadOnly: true},
						},
						SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: &no, ReadOnlyRootFilesystem: ptr(true),
							Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi")},
						},
						TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
					}},
				},
			},
		},
	}
	jobs := j.Client.BatchV1().Jobs(j.Namespace)
	created, err := jobs.Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("failed model: starting the build Job: %w", err)
	}
	name := created.Name
	background := metav1.DeletePropagationBackground
	cancel := func() {
		dctx, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		_ = jobs.Delete(dctx, name, metav1.DeleteOptions{PropagationPolicy: &background})
	}
	for {
		select {
		case <-ctx.Done():
			cancel()
			return fmt.Errorf("build cancelled: %w", ctx.Err())
		case <-time.After(3 * time.Second):
		}
		got, err := jobs.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			continue
		}
		for _, c := range got.Status.Conditions {
			if c.Status != corev1.ConditionTrue {
				continue
			}
			switch c.Type {
			case batchv1.JobComplete:
				return nil
			case batchv1.JobFailed:
				msg := j.terminationMessage(ctx, name)
				if msg == "" {
					msg = "failed model: the build Job failed: " + c.Reason + ": " + c.Message
				}
				return fmt.Errorf("%s", msg)
			}
		}
	}
}

// terminationMessage is the build container's named failure.
func (j JobDBT) terminationMessage(ctx context.Context, job string) string {
	pods, err := j.Client.CoreV1().Pods(j.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + job})
	if err != nil {
		return ""
	}
	for _, p := range pods.Items {
		for _, cs := range p.Status.ContainerStatuses {
			if t := cs.State.Terminated; t != nil && strings.TrimSpace(t.Message) != "" {
				return strings.TrimSpace(t.Message)
			}
		}
	}
	return ""
}

func ptr[T any](v T) *T { return &v }

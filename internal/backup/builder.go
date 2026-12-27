package backup

import (
	"fmt"
	"path"
	"regexp"
	"strconv"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	v1alpha1 "github.com/pkr-lab/capulus-operator/api/v1alpha1"
)

const (
	LabelManagedBy = "app.kubernetes.io/managed-by"
	LabelBackup    = "capulus.homeserver/backup"
	ManagedByValue = "capulus-operator"

	stagePath   = "/stage"
	sourcesPath = "/sources"
	repoPath    = "/repo"
	cachePath   = "/cache"

	volumeRepo           = "repo"
	volumeStage          = "stage"
	volumeCache          = "cache"
	sourceVolumePrefix   = "source-"
	stageContainerPrefix = "stage-"

	defaultPostgresPort = 5432
	defaultCheckSubset  = "5%"
	defaultTimeZone     = "Europe/Berlin"
	defaultHistoryLimit = 3
	jobBackoffLimit     = 2
	jobDeadlineSeconds  = 6 * 60 * 60

	capabilityAll    corev1.Capability = "ALL"
	capabilityNetRaw corev1.Capability = "NET_RAW"
)

var (
	sqliteFilePattern = regexp.MustCompile(`^(\.|[A-Za-z0-9_][A-Za-z0-9._-]*|\.[A-Za-z0-9_-][A-Za-z0-9._-]*|\.\.[A-Za-z0-9._-]+)(/+(\.|[A-Za-z0-9_-][A-Za-z0-9._-]*|\.[A-Za-z0-9_-][A-Za-z0-9._-]*|\.\.[A-Za-z0-9._-]+))*$`)
	databasePattern   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
)

type Defaults struct {
	ResticImage   string
	SQLiteImage   string
	PostgresImage string
}

const resticScript = `set -eu
restic cat config >/dev/null 2>&1 || restic init
restic backup --host "$BACKUP_HOST" --tag "$BACKUP_TAG" "$@"
restic forget --host "$BACKUP_HOST" --tag "$BACKUP_TAG" --group-by host,tags --keep-daily "$KEEP_DAILY" --keep-weekly "$KEEP_WEEKLY" --keep-monthly "$KEEP_MONTHLY" --prune
restic check --read-data-subset="$CHECK_SUBSET"
echo "fertig: $(date -Iseconds)"
`

const sqliteScript = `set -eu
installed=0
for i in $(seq 1 6); do
  if apk add --no-cache sqlite >/dev/null; then installed=1; break; fi
  sleep 20
done
[ "$installed" = "1" ]
src="$1"; dst="$2"; check="$3"
mkdir -p "$(dirname "$dst")"
sqlite3 -readonly "$src" ".backup '$dst'"
if [ "$check" = "true" ]; then
  sqlite3 "$dst" "pragma integrity_check" | grep -qx ok
fi
`

const postgresScript = `set -eu
for i in $(seq 1 15); do
  pg_isready -h "$1" -p "$2" -U "$3" && break
  sleep 2
done
mkdir -p "$(dirname "$5")"
pg_dump -h "$1" -p "$2" -U "$3" -d "$4" -F c -f "$5"
`

func Labels(b *v1alpha1.Backup) map[string]string {
	return map[string]string{
		LabelManagedBy: ManagedByValue,
		LabelBackup:    b.Name,
	}
}

func BuildCronJob(b *v1alpha1.Backup, d Defaults) (*batchv1.CronJob, error) {
	if err := validate(b); err != nil {
		return nil, err
	}

	images := resolveImages(b, d)
	host := b.Spec.Host
	if host == "" {
		host = b.Name
	}

	volumes := []corev1.Volume{
		{Name: volumeRepo, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: b.Spec.Repository.PVCName}}},
		{Name: volumeStage, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: volumeCache, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
	resticMounts := []corev1.VolumeMount{
		{Name: volumeRepo, MountPath: repoPath},
		{Name: volumeStage, MountPath: stagePath},
		{Name: volumeCache, MountPath: cachePath},
	}

	var initContainers []corev1.Container
	var backupArgs []string
	staged := false

	for _, s := range b.Spec.Sources {
		srcDir := path.Join(sourcesPath, s.Name)
		stageDir := path.Join(stagePath, s.Name)
		volName := sourceVolumePrefix + s.Name

		if s.PVCName != "" {
			volumes = append(volumes, corev1.Volume{
				Name: volName,
				VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: s.PVCName,
					ReadOnly:  true,
				}},
			})
		}
		srcMount := corev1.VolumeMount{Name: volName, MountPath: srcDir, ReadOnly: true}

		switch s.Type {
		case v1alpha1.SourceTypeFiles:
			resticMounts = append(resticMounts, srcMount)
			backupArgs = append(backupArgs, srcDir)

		case v1alpha1.SourceTypeSQLite:
			staged = true
			resticMounts = append(resticMounts, srcMount)
			backupArgs = append(backupArgs, srcDir, "--exclude", path.Join(srcDir, s.SQLite.File)+"*")
			dst := path.Join(stageDir, path.Base(s.SQLite.File))
			initContainers = append(initContainers, corev1.Container{
				Name:            stageContainerPrefix + s.Name,
				Image:           images.SQLiteImage,
				ImagePullPolicy: corev1.PullIfNotPresent,
				Command:         []string{"sh", "-c", sqliteScript, "stage", path.Join(srcDir, s.SQLite.File), dst, strconv.FormatBool(s.SQLite.IntegrityCheck)},
				VolumeMounts:    []corev1.VolumeMount{srcMount, {Name: volumeStage, MountPath: stagePath}},
				Resources:       b.Spec.Resources,
				SecurityContext: containerSecurityContext(capabilityNetRaw),
			})

		case v1alpha1.SourceTypePostgres:
			staged = true
			pg := s.Postgres
			dst := path.Join(stageDir, pg.Database+".dump")
			initContainers = append(initContainers, corev1.Container{
				Name:            stageContainerPrefix + s.Name,
				Image:           images.PostgresImage,
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{{
					Name:      "PGPASSWORD",
					ValueFrom: &corev1.EnvVarSource{SecretKeyRef: pg.PasswordSecretRef.DeepCopy()},
				}},
				Command:      []string{"sh", "-c", postgresScript, "stage", pg.Host, strconv.Itoa(int(pgPort(pg))), pg.User, pg.Database, dst},
				VolumeMounts: []corev1.VolumeMount{{Name: volumeStage, MountPath: stagePath}},
				Resources:    b.Spec.Resources,

				SecurityContext: containerSecurityContext(capabilityAll),
			})
		}
	}

	if staged {
		backupArgs = append([]string{stagePath}, backupArgs...)
	}
	for _, e := range b.Spec.Exclude {
		backupArgs = append(backupArgs, "--exclude", e)
	}

	restic := corev1.Container{
		Name:            "restic",
		Image:           images.ResticImage,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Env: []corev1.EnvVar{
			{Name: "RESTIC_REPOSITORY", Value: repoPath},
			{Name: "RESTIC_CACHE_DIR", Value: cachePath},
			{Name: "RESTIC_PASSWORD", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: b.Spec.Repository.PasswordSecretRef.DeepCopy()}},
			{Name: "BACKUP_HOST", Value: host},
			{Name: "BACKUP_TAG", Value: b.Name},
			{Name: "KEEP_DAILY", Value: strconv.Itoa(int(b.Spec.Retention.KeepDaily))},
			{Name: "KEEP_WEEKLY", Value: strconv.Itoa(int(b.Spec.Retention.KeepWeekly))},
			{Name: "KEEP_MONTHLY", Value: strconv.Itoa(int(b.Spec.Retention.KeepMonthly))},
			{Name: "CHECK_SUBSET", Value: checkSubset(b)},
		},
		Command:      append([]string{"sh", "-c", resticScript, "restic-backup"}, backupArgs...),
		Resources:    b.Spec.Resources,
		VolumeMounts: resticMounts,

		SecurityContext: containerSecurityContext(capabilityNetRaw),
	}

	labels := Labels(b)

	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{
			Name:      b.Name,
			Namespace: b.Namespace,
			Labels:    labels,
		},
		Spec: batchv1.CronJobSpec{
			Schedule:                   b.Spec.Schedule,
			TimeZone:                   ptr.To(timeZone(b)),
			Suspend:                    ptr.To(b.Spec.Suspend),
			ConcurrencyPolicy:          batchv1.ForbidConcurrent,
			FailedJobsHistoryLimit:     ptr.To(historyLimit(b.Spec.FailedJobsHistoryLimit)),
			SuccessfulJobsHistoryLimit: ptr.To(historyLimit(b.Spec.SuccessfulJobsHistoryLimit)),
			JobTemplate: batchv1.JobTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: batchv1.JobSpec{
					BackoffLimit:          ptr.To(int32(jobBackoffLimit)),
					ActiveDeadlineSeconds: ptr.To(int64(jobDeadlineSeconds)),
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: labels},
						Spec: corev1.PodSpec{
							RestartPolicy:                corev1.RestartPolicyNever,
							AutomountServiceAccountToken: ptr.To(false),
							SecurityContext: &corev1.PodSecurityContext{
								SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
							},
							InitContainers: initContainers,
							Containers:     []corev1.Container{restic},
							Volumes:        volumes,
						},
					},
				},
			},
		},
	}
	return cj, nil
}

func containerSecurityContext(drop corev1.Capability) *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{drop}},
	}
}

func validate(b *v1alpha1.Backup) error {
	if len(b.Spec.Sources) == 0 {
		return fmt.Errorf("mindestens eine Quelle nötig")
	}
	seen := map[string]bool{}
	for _, s := range b.Spec.Sources {
		if seen[s.Name] {
			return fmt.Errorf("Quelle %q doppelt", s.Name)
		}
		seen[s.Name] = true
		switch s.Type {
		case v1alpha1.SourceTypeFiles:
			if s.PVCName == "" {
				return fmt.Errorf("Quelle %q: pvcName fehlt", s.Name)
			}
		case v1alpha1.SourceTypeSQLite:
			if s.PVCName == "" || s.SQLite == nil || s.SQLite.File == "" {
				return fmt.Errorf("Quelle %q: pvcName und sqlite.file nötig", s.Name)
			}
			if !sqliteFilePattern.MatchString(s.SQLite.File) {
				return fmt.Errorf("Quelle %q: sqlite.file %q ist ungültig", s.Name, s.SQLite.File)
			}
		case v1alpha1.SourceTypePostgres:
			if s.Postgres == nil {
				return fmt.Errorf("Quelle %q: postgres fehlt", s.Name)
			}
			if !databasePattern.MatchString(s.Postgres.Database) {
				return fmt.Errorf("Quelle %q: postgres.database %q ist ungültig", s.Name, s.Postgres.Database)
			}
		default:
			return fmt.Errorf("Quelle %q: unbekannter Typ %q", s.Name, s.Type)
		}
	}
	return nil
}

func resolveImages(b *v1alpha1.Backup, d Defaults) Defaults {
	out := d
	if b.Spec.Images.Restic != "" {
		out.ResticImage = b.Spec.Images.Restic
	}
	if b.Spec.Images.SQLite != "" {
		out.SQLiteImage = b.Spec.Images.SQLite
	}
	if b.Spec.Images.Postgres != "" {
		out.PostgresImage = b.Spec.Images.Postgres
	}
	return out
}

func pgPort(p *v1alpha1.PostgresSource) int32 {
	if p.Port == 0 {
		return defaultPostgresPort
	}
	return p.Port
}

func checkSubset(b *v1alpha1.Backup) string {
	if b.Spec.CheckReadDataSubset == "" {
		return defaultCheckSubset
	}
	return b.Spec.CheckReadDataSubset
}

func timeZone(b *v1alpha1.Backup) string {
	if b.Spec.TimeZone == "" {
		return defaultTimeZone
	}
	return b.Spec.TimeZone
}

func historyLimit(v *int32) int32 {
	if v == nil {
		return defaultHistoryLimit
	}
	return *v
}

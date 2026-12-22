package naming

const (
	AnnotationCancelBackup    = perconaPrefix + "cancel-backup"
	AnnotationRestoreName     = perconaPrefix + "restore-name"
	AnnotationSSLHash         = perconaPrefix + "ssl-hash"
	AnnotationPBMTLSHash      = perconaPrefix + "pbm-tls-hash"
	AnnotationSSLInternalHash = perconaPrefix + "ssl-internal-hash"
	AnnotationConfigHash      = perconaPrefix + "configuration-hash"

	// AnnotationRestoreBootstrap lists, comma separated, the replsets of a cluster that
	// start with only a majority of their voting members after a physical or snapshot
	// restore (see backup.RestoreBootstrapSize).
	AnnotationRestoreBootstrap = perconaPrefix + "restore-bootstrap"
)

const AnnotationKubectlRestartedAt = "kubectl.kubernetes.io/restartedAt"

const (
	AnnotationExternalDNSHostname = "external-dns.alpha.kubernetes.io/hostname"
	AnnotationExternalDNSTTL      = "external-dns.alpha.kubernetes.io/ttl"
	AnnotationExternalDNSManaged  = perconaPrefix + "external-dns-managed"
)

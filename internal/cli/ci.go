package cli

import (
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/magelift/magelift/internal/config"
	"github.com/spf13/cobra"
)

//go:embed ci_setup_pulumi.bash
var setupPulumiScript string

const checkoutAction = "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1"
const setupDockerAction = "docker/setup-docker-action@3f1ab1ab0e29231562e4db4ca600c1a49653bac6 # v5.7.0"
const dockerEngineRelease = "v29.10.1"
const setupBuildxAction = "docker/setup-buildx-action@f87e5991a6d7451dcb8d9637bfbc97413f497069 # v4.4.1"
const dockerLoginAction = "docker/login-action@8aa5831fb8d48d8f76594c7ddde61ae58019f550 # v4.8.0"
const configureAWSAction = "aws-actions/configure-aws-credentials@45666896f5d8e0f10ae255413f3a4cdd03bdc8f5 # v6.3.1"
const gcpAuthAction = "google-github-actions/auth@7c6bc770dae815cd3e89ee6cdf493a5fab2cc093 # v3"
const gcpSetupAction = "google-github-actions/setup-gcloud@aa5489c8933f4cc7a4f7d45035b3b1440c9c10db # v3.0.1"
const cosignInstallerAction = "sigstore/cosign-installer@881c63bd87e38389154debd8331404ce7ca8a3ab # v4.1.4"
const cosignRelease = "v3.1.6"

var releaseVersionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?$`)

type ciFlags struct {
	path          string
	version       string
	replace       bool
	checkTemplate bool
}

type ciWorkflowGenerator interface {
	Target() string
	Validate(config.Config) error
	WriteBuildAuth(*strings.Builder)
	WriteEnvironmentSetup(*strings.Builder, config.Config, string, string, string, string)
}

type awsCIWorkflowGenerator struct{}

func (awsCIWorkflowGenerator) Target() string { return "aws/ecs-fargate" }

func (awsCIWorkflowGenerator) Validate(cfg config.Config) error {
	if cfg.Target.Provider != "aws" {
		return fmt.Errorf("ci generator target is aws/ecs-fargate, got %q/%q", cfg.Target.Provider, cfg.Target.Runtime)
	}
	if cfg.Target.Runtime != "ecs-fargate" {
		return fmt.Errorf("ci generate does not support runtime %q for provider aws", cfg.Target.Runtime)
	}
	return nil
}

type gcpCIWorkflowGenerator struct{}

func (gcpCIWorkflowGenerator) Target() string { return "gcp/gke" }

func (gcpCIWorkflowGenerator) Validate(cfg config.Config) error {
	if cfg.Target.Provider != "gcp" {
		return fmt.Errorf("ci generator target is gcp/gke, got %q/%q", cfg.Target.Provider, cfg.Target.Runtime)
	}
	if cfg.Target.Runtime != "gke-autopilot" && cfg.Target.Runtime != "gke-standard" {
		return fmt.Errorf("ci generate does not support runtime %q for provider gcp", cfg.Target.Runtime)
	}
	if cfg.Target.GCP == nil || strings.TrimSpace(cfg.Target.GCP.Project) == "" {
		return errors.New("GCP CI requires target.gcp.project")
	}
	if strings.TrimSpace(gcpRegion(cfg)) == "" {
		return errors.New("GCP CI requires target.gcp.region or defaults.region")
	}
	return nil
}

func ciWorkflowGeneratorFor(cfg config.Config) (ciWorkflowGenerator, error) {
	switch cfg.Target.Provider + "/" + cfg.Target.Runtime {
	case "azure/aks":
		return azureCIWorkflowGenerator{}, nil
	case "aws/ecs-fargate":
		return awsCIWorkflowGenerator{}, nil
	case "gcp/gke-autopilot", "gcp/gke-standard":
		return gcpCIWorkflowGenerator{}, nil
	default:
		return nil, fmt.Errorf("ci generator is not registered for target %q/%q", cfg.Target.Provider, cfg.Target.Runtime)
	}
}

func gcpRegion(cfg config.Config) string {
	if cfg.Target.GCP != nil && strings.TrimSpace(cfg.Target.GCP.Region) != "" {
		return strings.TrimSpace(cfg.Target.GCP.Region)
	}
	return strings.TrimSpace(cfg.Defaults.Region)
}

func ciCommand(o *options) *cobra.Command {
	flags := &ciFlags{version: Version}
	command := &cobra.Command{Use: "ci", Short: "Generate and validate GitHub Actions workflows"}
	generate := &cobra.Command{Use: "generate", Short: "Generate the GitHub Actions workflow", Args: cobra.NoArgs, RunE: func(*cobra.Command, []string) error {
		workflow, path, err := expectedWorkflow(o, flags)
		if err != nil {
			return invalid(err)
		}
		result, err := writeWorkflow(path, workflow, flags.replace)
		if err != nil {
			return err
		}
		payload := map[string]any{"changed": result.Changed, "path": path, "sha256": fmt.Sprintf("%x", sha256.Sum256(workflow))}
		if result.CandidatePath != "" {
			payload["candidatePath"] = result.CandidatePath
		}
		return o.write(payload)
	}}
	validate := &cobra.Command{Use: "validate", Short: "Validate the GitHub Actions workflow", Args: cobra.NoArgs, RunE: func(*cobra.Command, []string) error {
		expected, path, err := expectedWorkflow(o, flags)
		if err != nil {
			return invalid(err)
		}
		result, err := validateWorkflowFile(path, expected, flags.checkTemplate)
		if err != nil {
			return err
		}
		return o.write(result)
	}}
	generate.Flags().BoolVar(&flags.replace, "replace", false, "replace an existing workflow that differs from the MageLift template")
	validate.Flags().BoolVar(&flags.checkTemplate, "check-template", false, "require the workflow to match the current MageLift template exactly")
	for _, subcommand := range []*cobra.Command{generate, validate} {
		subcommand.Flags().StringVar(&flags.path, "path", "", "workflow output path")
		subcommand.Flags().StringVar(&flags.version, "magelift-version", flags.version, "MageLift release version installed by CI")
		command.AddCommand(subcommand)
	}
	return command
}

func expectedWorkflow(o *options, flags *ciFlags) ([]byte, string, error) {
	if filepath.IsAbs(o.configPath) {
		// The generated workflow runs from the repository root, which is the
		// directory containing the single project configuration file.
		o.configPath = filepath.Clean(o.configPath)
	}
	file, err := o.load()
	if err != nil {
		return nil, "", err
	}
	environments := file.Environments()
	if len(environments) == 0 {
		return nil, "", errors.New("at least one environment is required")
	}
	var generator ciWorkflowGenerator
	var targetKey string
	var targetConfig config.Config
	for _, environment := range environments {
		effective, err := file.Resolve(environment, config.ResolveOptions{})
		if err != nil {
			return nil, "", fmt.Errorf("environment %s: %w", environment, err)
		}
		currentGenerator, err := ciWorkflowGeneratorFor(effective.Config)
		if err != nil {
			return nil, "", fmt.Errorf("environment %s: %w", environment, err)
		}
		if generator == nil {
			generator = currentGenerator
			targetKey = effective.Config.Target.Provider + "/" + effective.Config.Target.Runtime
			targetConfig = effective.Config
		} else if target := effective.Config.Target.Provider + "/" + effective.Config.Target.Runtime; target != targetKey {
			return nil, "", fmt.Errorf("environment %s resolves to target %q, but workflow generation already selected %q; mixed provider/runtime targets are not supported", environment, target, targetKey)
		}
		if err := currentGenerator.Validate(effective.Config); err != nil {
			return nil, "", fmt.Errorf("environment %s: %w", environment, err)
		}
	}
	version := flags.version
	if !strings.HasPrefix(version, "v") {
		version = "v" + version
	}
	if !releaseVersionPattern.MatchString(version) {
		return nil, "", errors.New("ci generation requires an immutable MageLift release version such as v1.2.3")
	}
	projectRoot := filepath.Dir(filepath.Clean(o.configPath))
	path := flags.path
	if path == "" {
		path = filepath.Join(projectRoot, ".github", "workflows", "magelift.yml")
	} else if !filepath.IsAbs(path) {
		path = filepath.Join(projectRoot, path)
	}
	workflow := renderWorkflow(filepath.Base(o.configPath), version, environments, generator, targetConfig, targetKey)
	return workflow, filepath.Clean(path), nil
}

func renderWorkflow(configFile, version string, environments []string, generator ciWorkflowGenerator, targetConfig config.Config, targetKey string) []byte {
	var workflow strings.Builder
	buildEnvironment := "build"
	testOnly := len(environments) == 1 && environments[0] == "test"
	if targetConfig.Target.Provider == "gcp" || targetConfig.Target.Provider == "azure" {
		buildEnvironment = "build"
	}
	workflow.WriteString("name: MageLift CI\n\n")
	workflow.WriteString("# target: " + targetKey + "\n\n")
	if testOnly {
		workflow.WriteString("on:\n  pull_request:\n  push:\n    branches: [main]\n  workflow_dispatch:\n\n")
	} else {
		workflow.WriteString("on:\n  pull_request:\n    types: [opened, synchronize, reopened]\n  pull_request_target:\n    types: [labeled, unlabeled, closed]\n    branches: [main]\n  push:\n    branches: [main]\n  schedule:\n    - cron: '17 * * * *'\n  workflow_dispatch:\n    inputs:\n      environment:\n        description: Environment to deploy\n        required: true\n        type: string\n      release_digest:\n        description: Existing signed digest for production promotion\n        type: string\n      artifact_run_id:\n        description: Successful source build run for production promotion\n        type: string\n\n")
	}
	workflow.WriteString("permissions:\n  contents: read\n\n")
	workflow.WriteString("jobs:\n  validate:\n    name: Validate ${{ matrix.environment }}\n    runs-on: ubuntu-latest\n")
	workflow.WriteString("    strategy:\n      fail-fast: false\n      matrix:\n        environment:\n")
	for _, environment := range environments {
		workflow.WriteString("          - " + strconv.Quote(environment) + "\n")
	}
	workflow.WriteString("    steps:\n")
	workflow.WriteString("      - uses: " + checkoutAction + "\n        with:\n          persist-credentials: false\n          ref: ${{ github.event_name == 'pull_request_target' && github.event.pull_request.base.sha || github.sha }}\n")
	writeVerifiedInstall(&workflow, version, true)
	writeProviderInstall(&workflow, configFile)
	workflow.WriteString("      - name: Validate configuration\n        run: magelift --config " + shellQuote(configFile) + " --no-interaction config validate\n")
	workflow.WriteString("      - name: Resolve environment\n        run: magelift --config " + shellQuote(configFile) + " --env \"${{ matrix.environment }}\" --no-interaction --output json config effective > /dev/null\n")
	buildCondition := "github.ref == 'refs/heads/main' && (github.event_name == 'push' || (github.event_name == 'workflow_dispatch' && inputs.environment != 'production'))"
	if containsEnvironment(environments, "preview") {
		buildCondition += " || (github.event_name == 'pull_request_target' && github.ref == 'refs/heads/main' && github.base_ref == 'main' && github.event.action == 'labeled' && github.event.label.name == 'magelift-preview' && github.event.pull_request.head.repo.full_name == github.repository)"
	}
	if testOnly {
		buildCondition = "github.ref == 'refs/heads/main' && (github.event_name == 'push' || github.event_name == 'workflow_dispatch')"
	}
	workflow.WriteString("\n  build:\n    name: Build and sign immutable image\n    if: " + buildCondition + "\n    needs: validate\n    runs-on: ubuntu-latest\n")
	if buildEnvironment != "" {
		if containsEnvironment(environments, "preview") {
			workflow.WriteString("    environment: ${{ github.event_name == 'pull_request_target' && 'preview-build' || '" + buildEnvironment + "' }}\n")
		} else {
			workflow.WriteString("    environment: " + buildEnvironment + "\n")
		}
	}
	workflow.WriteString("    permissions:\n      contents: read\n      packages: write\n      id-token: write\n      attestations: write\n    outputs:\n      digest: ${{ steps.build.outputs.digest }}\n    steps:\n")
	workflow.WriteString("      - name: Check out shop source\n        uses: " + checkoutAction + "\n        with:\n          persist-credentials: false\n          ref: ${{ github.event.pull_request.head.sha || github.sha }}\n          path: shop\n      - name: Check out trusted build configuration\n        uses: " + checkoutAction + "\n        with:\n          ref: ${{ github.event.pull_request.base.sha || github.sha }}\n          persist-credentials: false\n          path: project\n")
	workflow.WriteString("      - name: Verify source identity\n        env:\n          SOURCE_SHA: ${{ github.event.pull_request.head.sha || github.sha }}\n        run: |\n          set -eu\n          printf '%s' \"$SOURCE_SHA\" | grep -Eq '^[a-f0-9]{40}$'\n          test \"$(git -C shop rev-parse HEAD)\" = \"$SOURCE_SHA\"\n          test -f shop/composer.lock\n          test ! -L shop/composer.lock\n")

	workflow.WriteString("      - uses: " + setupDockerAction + "\n        with:\n          version: " + dockerEngineRelease + "\n")
	workflow.WriteString("      - uses: " + setupBuildxAction + "\n        with:\n          version: v0.39.1\n          driver-opts: image=moby/buildkit:v0.35.1@sha256:baf6138eb8c37644800c7c913fba051e840ebb9ba13eaf92d92ef9a1712d0b4c\n      - uses: " + cosignInstallerAction + "\n        with:\n          cosign-release: " + cosignRelease + "\n")
	writeVerifiedInstall(&workflow, version, false)
	generator.WriteBuildAuth(&workflow)
	writeRegistryBuildAuth(&workflow, targetConfig.Target.Provider)
	writeBuildAndArchive(&workflow, configFile)

	if containsEnvironment(environments, "preview") {
		workflow.WriteString("\n  preview:\n    name: Preview infrastructure\n    if: github.event_name == 'pull_request_target' && github.ref == 'refs/heads/main' && github.base_ref == 'main' && github.event.action == 'labeled' && github.event.label.name == 'magelift-preview' && github.event.pull_request.head.repo.full_name == github.repository\n    needs: [validate, build]\n    runs-on: ubuntu-latest\n    environment: preview\n    concurrency:\n      group: magelift-preview-${{ github.repository }}-${{ github.event.pull_request.number }}\n      cancel-in-progress: false\n    permissions:\n      contents: read\n      actions: read\n      id-token: write\n    steps:\n")
		generator.WriteEnvironmentSetup(&workflow, targetConfig, configFile, version, "MAGELIFT_PREVIEW_ROLE_ARN", "MAGELIFT_PREVIEW_ENV")
		writeBuildArtifactDownload(&workflow, false)
		writePreviewApplyStep(&workflow, configFile)
		workflow.WriteString("\n  preview-destroy:\n    name: Remove preview\n    if: github.event_name == 'pull_request_target' && github.ref == 'refs/heads/main' && github.base_ref == 'main' && github.event.pull_request.head.repo.full_name == github.repository && ((github.event.action == 'closed' && contains(github.event.pull_request.labels.*.name, 'magelift-preview')) || (github.event.action == 'unlabeled' && github.event.label.name == 'magelift-preview'))\n    runs-on: ubuntu-latest\n    environment: preview\n    concurrency:\n      group: magelift-preview-${{ github.repository }}-${{ github.event.pull_request.number }}\n      cancel-in-progress: false\n    permissions:\n      contents: read\n      actions: read\n      id-token: write\n    steps:\n")
		generator.WriteEnvironmentSetup(&workflow, targetConfig, configFile, version, "MAGELIFT_PREVIEW_ROLE_ARN", "MAGELIFT_PREVIEW_ENV")
		writePreviewDestroyStep(&workflow, configFile)
		workflow.WriteString("\n  preview-sweep:\n    name: Sweep expired previews\n    if: github.ref == 'refs/heads/main' && github.event_name == 'schedule'\n    needs: validate\n    runs-on: ubuntu-latest\n    environment: preview\n    permissions:\n      contents: read\n      id-token: write\n    steps:\n")
		generator.WriteEnvironmentSetup(&workflow, targetConfig, configFile, version, "MAGELIFT_PREVIEW_ROLE_ARN", "")
		workflow.WriteString("      - name: Destroy expired previews\n        run: |\n          test -n \"${{ vars.MAGELIFT_PREVIEW_ENV }}\"\n          magelift --config " + shellQuote(configFile) + " --env \"${{ vars.MAGELIFT_PREVIEW_ENV }}\" --preview-repository \"${{ github.repository }}\" --no-interaction --yes env sweep\n")
	}
	if containsEnvironment(environments, "test") {
		dispatch := "github.event_name == 'workflow_dispatch'"
		if !testOnly {
			dispatch = "(" + dispatch + " && inputs.environment == 'test')"
		}
		workflow.WriteString("\n  test:\n    name: Deploy test\n    if: github.ref == 'refs/heads/main' && (github.event_name == 'push' || " + dispatch + ") && needs.build.result == 'success'\n    needs: [validate, build]\n    runs-on: ubuntu-latest\n    environment: test\n    concurrency:\n      group: magelift-test-${{ github.repository }}\n      cancel-in-progress: false\n    permissions:\n      contents: read\n      actions: read\n      id-token: write\n    steps:\n")
		generator.WriteEnvironmentSetup(&workflow, targetConfig, configFile, version, "MAGELIFT_TEST_ROLE_ARN", "")
		writeBuildArtifactDownload(&workflow, false)
		workflow.WriteString("      - name: Deploy immutable digest\n        env:\n          DIGEST: ${{ needs.build.outputs.digest }}\n        run: magelift --config " + shellQuote(configFile) + " --env test --no-interaction --yes deploy --digest \"$DIGEST\"\n")
	}
	if containsEnvironment(environments, "staging") {
		workflow.WriteString("\n  staging:\n    name: Deploy staging\n    if: github.ref == 'refs/heads/main' && (github.event_name == 'push' || (github.event_name == 'workflow_dispatch' && inputs.environment == 'staging')) && needs.build.result == 'success'\n    needs: [validate, build]\n    runs-on: ubuntu-latest\n    environment: staging\n    permissions:\n      contents: read\n      actions: read\n      id-token: write\n    steps:\n")
		generator.WriteEnvironmentSetup(&workflow, targetConfig, configFile, version, "MAGELIFT_STAGING_ROLE_ARN", "MAGELIFT_STAGING_ENV")
		writeBuildArtifactDownload(&workflow, false)
		workflow.WriteString("      - name: Deploy immutable digest\n        env:\n          DEPLOY_ENV: ${{ vars.MAGELIFT_STAGING_ENV }}\n          DIGEST: ${{ needs.build.outputs.digest }}\n        run: |\n          test \"$DEPLOY_ENV\" = staging\n          magelift --config " + shellQuote(configFile) + " --env \"$DEPLOY_ENV\" --no-interaction --yes deploy --digest \"$DIGEST\"\n")
	}
	if containsEnvironment(environments, "uat") {
		workflow.WriteString("\n  uat:\n    name: Deploy UAT\n    if: github.ref == 'refs/heads/main' && github.event_name == 'workflow_dispatch' && inputs.environment == 'uat'\n    needs: [validate, build]\n    runs-on: ubuntu-latest\n    environment: uat\n    concurrency:\n      group: magelift-uat-${{ github.repository }}\n      cancel-in-progress: false\n    permissions:\n      contents: read\n      actions: read\n      id-token: write\n    steps:\n")
		generator.WriteEnvironmentSetup(&workflow, targetConfig, configFile, version, "MAGELIFT_UAT_ROLE_ARN", "")
		writeBuildArtifactDownload(&workflow, false)
		workflow.WriteString("      - name: Deploy immutable digest\n        env:\n          DIGEST: ${{ needs.build.outputs.digest }}\n        run: magelift --config " + shellQuote(configFile) + " --env uat --no-interaction --yes deploy --digest \"$DIGEST\"\n")
	}

	if containsEnvironment(environments, "production") {
		workflow.WriteString("\n  production:\n    name: Promote and deploy production\n    if: github.ref == 'refs/heads/main' && github.event_name == 'workflow_dispatch' && inputs.environment == 'production'\n    needs: validate\n    runs-on: ubuntu-latest\n    environment: production\n    permissions:\n      contents: read\n      actions: read\n      id-token: write\n    steps:\n")
		generator.WriteEnvironmentSetup(&workflow, targetConfig, configFile, version, "MAGELIFT_PRODUCTION_ROLE_ARN", "MAGELIFT_PRODUCTION_ENV")
		writeBuildArtifactDownload(&workflow, true)
		workflow.WriteString("      - name: Verify and promote digest\n        env:\n          DIGEST: ${{ inputs.release_digest }}\n          SIGNING_IDENTITY: ${{ vars.MAGELIFT_IMAGE_SIGNING_IDENTITY }}\n          SIGNING_ISSUER: ${{ vars.MAGELIFT_IMAGE_SIGNING_ISSUER }}\n        run: |\n          test -n \"$SIGNING_IDENTITY\"\n          test -n \"$SIGNING_ISSUER\"\n          magelift --config " + shellQuote(configFile) + " --env production --no-interaction --yes promote \\\n            --digest \"$DIGEST\" \\\n            --from staging \\\n            --certificate-identity \"$SIGNING_IDENTITY\" \\\n            --certificate-oidc-issuer \"$SIGNING_ISSUER\"\n")
		workflow.WriteString("      - name: Deploy promoted digest\n        env:\n          DIGEST: ${{ inputs.release_digest }}\n        run: magelift --config " + shellQuote(configFile) + " --env production --no-interaction --yes deploy --digest \"$DIGEST\"\n")
	}
	return []byte(workflow.String())
}

func containsEnvironment(environments []string, wanted string) bool {
	for _, environment := range environments {
		if environment == wanted {
			return true
		}
	}
	return false
}

func (awsCIWorkflowGenerator) WriteBuildAuth(workflow *strings.Builder) {
	workflow.WriteString("      - name: Configure AWS credentials\n        uses: " + configureAWSAction + "\n        with:\n          role-to-assume: ${{ vars.MAGELIFT_BUILD_ROLE_ARN }}\n          aws-region: ${{ vars.MAGELIFT_AWS_REGION }}\n          mask-aws-account-id: true\n")
}

func (awsCIWorkflowGenerator) WriteEnvironmentSetup(workflow *strings.Builder, _ config.Config, configFile string, version, roleVariable, environmentVariable string) {
	writeWorkflowCheckoutAndInstall(workflow, configFile, version)
	workflow.WriteString("      - name: Configure AWS credentials\n        uses: " + configureAWSAction + "\n        with:\n          role-to-assume: ${{ vars." + roleVariable + " }}\n          aws-region: ${{ vars.MAGELIFT_AWS_REGION }}\n          mask-aws-account-id: true\n")
	if environmentVariable != "" {
		workflow.WriteString("      - name: Validate environment variable\n        env:\n          DEPLOY_ENV: ${{ vars." + environmentVariable + " }}\n        run: test -n \"$DEPLOY_ENV\"\n")
	}
}

func (gcpCIWorkflowGenerator) WriteBuildAuth(workflow *strings.Builder) {
	workflow.WriteString("      - name: Validate GCP federation variables\n        env:\n          GCP_PROJECT_ID: ${{ vars.MAGELIFT_GCP_PROJECT_ID }}\n          GCP_WIF_PROVIDER: ${{ vars.MAGELIFT_GCP_WORKLOAD_IDENTITY_PROVIDER }}\n          GCP_SERVICE_ACCOUNT: ${{ vars.MAGELIFT_GCP_BUILD_SERVICE_ACCOUNT }}\n        run: |\n          test -n \"$GCP_PROJECT_ID\"\n          test -n \"$GCP_WIF_PROVIDER\"\n          test -n \"$GCP_SERVICE_ACCOUNT\"\n")
	writeGCPAuth(workflow, "MAGELIFT_GCP_BUILD_SERVICE_ACCOUNT")
}

func (gcpCIWorkflowGenerator) WriteEnvironmentSetup(workflow *strings.Builder, cfg config.Config, configFile string, version, roleVariable, environmentVariable string) {
	writeWorkflowCheckoutAndInstall(workflow, configFile, version)
	accountVariable := "MAGELIFT_GCP_PREVIEW_SERVICE_ACCOUNT"
	switch environmentVariable {
	case "MAGELIFT_STAGING_ENV":
		accountVariable = "MAGELIFT_GCP_STAGING_SERVICE_ACCOUNT"
	case "MAGELIFT_PRODUCTION_ENV":
		accountVariable = "MAGELIFT_GCP_PRODUCTION_SERVICE_ACCOUNT"
	}
	if roleVariable == "MAGELIFT_UAT_ROLE_ARN" {
		accountVariable = "MAGELIFT_GCP_UAT_SERVICE_ACCOUNT"
	}
	if roleVariable == "MAGELIFT_TEST_ROLE_ARN" {
		accountVariable = "MAGELIFT_GCP_TEST_SERVICE_ACCOUNT"
	}
	project := cfg.Target.GCP.Project
	region := gcpRegion(cfg)
	workflow.WriteString("      - name: Validate GCP deployment variables\n        env:\n          GCP_PROJECT_ID: ${{ vars.MAGELIFT_GCP_PROJECT_ID }}\n          GCP_REGION: ${{ vars.MAGELIFT_GCP_REGION }}\n          GCP_WIF_PROVIDER: ${{ vars.MAGELIFT_GCP_WORKLOAD_IDENTITY_PROVIDER }}\n          GCP_SERVICE_ACCOUNT: ${{ vars." + accountVariable + " }}\n")
	if environmentVariable != "" {
		workflow.WriteString("          DEPLOY_ENV: ${{ vars." + environmentVariable + " }}\n")
	}
	workflow.WriteString("        run: |\n          set -eu\n          test -n \"$GCP_PROJECT_ID\"\n          test \"$GCP_PROJECT_ID\" = " + shellQuote(project) + "\n          test -n \"$GCP_REGION\"\n          test \"$GCP_REGION\" = " + shellQuote(region) + "\n          test -n \"$GCP_WIF_PROVIDER\"\n          test -n \"$GCP_SERVICE_ACCOUNT\"\n")
	if environmentVariable != "" {
		workflow.WriteString("          test -n \"$DEPLOY_ENV\"\n")
	}
	writeGCPAuth(workflow, accountVariable)
}

func writeGCPAuth(workflow *strings.Builder, accountVariable string) {
	workflow.WriteString("      - name: Authenticate to Google Cloud\n        uses: " + gcpAuthAction + "\n        with:\n          project_id: ${{ vars.MAGELIFT_GCP_PROJECT_ID }}\n          workload_identity_provider: ${{ vars.MAGELIFT_GCP_WORKLOAD_IDENTITY_PROVIDER }}\n          service_account: ${{ vars." + accountVariable + " }}\n          create_credentials_file: true\n          export_environment_variables: true\n          cleanup_credentials: true\n")
	writeGCPIdentityFileRelocation(workflow)
	workflow.WriteString("      - name: Set up Google Cloud SDK\n        uses: " + gcpSetupAction + "\n        with:\n          project_id: ${{ vars.MAGELIFT_GCP_PROJECT_ID }}\n          version: '594.0.0'\n")
}

func writeWorkflowCheckoutAndInstall(workflow *strings.Builder, configFile, version string) {
	workflow.WriteString("      - uses: " + checkoutAction + "\n        with:\n          persist-credentials: false\n          ref: ${{ github.event.pull_request.base.sha || github.sha }}\n")
	workflow.WriteString("      - name: Install Pulumi CLI\n        run: |\n")
	for line := range strings.Lines(setupPulumiScript) {
		workflow.WriteString("          " + line)
	}
	writeVerifiedInstall(workflow, version, true)
	writeProviderInstall(workflow, configFile)
}

// writeProviderInstall fetches the verified provider plugin after the CLI
// is on PATH. A committed magelift.providers.lock pins the version;
// otherwise install bootstraps the CLI's release version. The step runs
// everywhere the CLI install runs: no job may assume a provider.
func writeProviderInstall(workflow *strings.Builder, configFile string) {
	workflow.WriteString("      - name: Install MageLift provider\n        run: magelift --config " + shellQuote(configFile) + " providers install\n")
}

// writeVerifiedInstall installs the pinned release binary: Sigstore bundle
// on checksums.txt, archive checksum, extract to PATH. Every step fails
// closed; no toolchain compile. cosignInstaller adds the cosign-installer
// step for jobs that do not already install cosign (generated jobs all run
// ubuntu-latest, so the linux/amd64 archive is correct).
func writeVerifiedInstall(workflow *strings.Builder, version string, cosignInstaller bool) {
	if cosignInstaller {
		workflow.WriteString("      - uses: " + cosignInstallerAction + "\n        with:\n          cosign-release: " + cosignRelease + "\n")
	}
	workflow.WriteString("      - name: Install MageLift\n        env:\n          MAGELIFT_VERSION: " + version + "\n        run: |\n")
	workflow.WriteString("          set -eu\n")
	workflow.WriteString("          archive=\"magelift_${MAGELIFT_VERSION#v}_linux_amd64.tar.gz\"\n")
	workflow.WriteString("          base=\"https://github.com/magelift/magelift/releases/download/$MAGELIFT_VERSION\"\n")
	workflow.WriteString("          tmp=\"$(mktemp -d)\"\n")
	workflow.WriteString("          trap 'rm -rf \"$tmp\"' EXIT\n")
	workflow.WriteString("          curl -fsSL -o \"$tmp/$archive\" \"$base/$archive\"\n")
	workflow.WriteString("          curl -fsSL -o \"$tmp/checksums.txt\" \"$base/checksums.txt\"\n")
	workflow.WriteString("          curl -fsSL -o \"$tmp/checksums.txt.sigstore.json\" \"$base/checksums.txt.sigstore.json\"\n")
	workflow.WriteString("          cosign verify-blob --bundle \"$tmp/checksums.txt.sigstore.json\" --certificate-identity \"https://github.com/magelift/magelift/.github/workflows/release.yml@refs/tags/$MAGELIFT_VERSION\" --certificate-oidc-issuer https://token.actions.githubusercontent.com \"$tmp/checksums.txt\"\n")
	workflow.WriteString("          (cd \"$tmp\" && grep \" $archive$\" checksums.txt | sha256sum -c -)\n")
	workflow.WriteString("          tar -xzf \"$tmp/$archive\" -C \"$tmp\" magelift\n")
	workflow.WriteString("          sudo install -m 0755 \"$tmp/magelift\" /usr/local/bin/magelift\n")
	workflow.WriteString("          magelift version\n")
}

func writePreviewApplyStep(workflow *strings.Builder, configFile string) {
	workflow.WriteString("      - name: Preview selected environment\n        env:\n          DIGEST: ${{ needs.build.outputs.digest }}\n          PREVIEW_CHANGED_AT: ${{ github.event.pull_request.updated_at }}\n          PREVIEW_ENV: ${{ vars.MAGELIFT_PREVIEW_ENV }}\n          PREVIEW_REPOSITORY: ${{ github.repository }}\n          PREVIEW_NUMBER: ${{ github.event.pull_request.number }}\n          PREVIEW_BRANCH: ${{ github.head_ref }}\n          PREVIEW_COMMIT: ${{ github.event.pull_request.head.sha }}\n          PREVIEW_GENERATION: ${{ github.run_id }}\n        run: |\n          set -eu\n          test -n \"$PREVIEW_ENV\"\n          test -n \"$PREVIEW_REPOSITORY\"\n          test -n \"$PREVIEW_NUMBER\"\n          test -n \"$PREVIEW_COMMIT\"\n          magelift --config " + shellQuote(configFile) + " --env \"$PREVIEW_ENV\" --preview-repository \"$PREVIEW_REPOSITORY\" --preview-number \"$PREVIEW_NUMBER\" --preview-branch \"$PREVIEW_BRANCH\" --preview-commit \"$PREVIEW_COMMIT\" --preview-generation \"$PREVIEW_GENERATION\" --preview-updated-at \"$PREVIEW_CHANGED_AT\" --no-interaction --yes deploy --digest \"$DIGEST\"\n")
}

func writePreviewDestroyStep(workflow *strings.Builder, configFile string) {
	workflow.WriteString("      - name: Destroy preview environment\n        env:\n          PREVIEW_ENV: ${{ vars.MAGELIFT_PREVIEW_ENV }}\n          PREVIEW_REPOSITORY: ${{ github.repository }}\n          PREVIEW_NUMBER: ${{ github.event.pull_request.number }}\n          PREVIEW_BRANCH: ${{ github.head_ref }}\n          PREVIEW_COMMIT: ${{ github.event.pull_request.head.sha }}\n          PREVIEW_GENERATION: ${{ github.run_id }}\n        run: |\n          set -eu\n          test -n \"$PREVIEW_ENV\"\n          test -n \"$PREVIEW_REPOSITORY\"\n          test -n \"$PREVIEW_NUMBER\"\n          test -n \"$PREVIEW_COMMIT\"\n          magelift --config " + shellQuote(configFile) + " --env \"$PREVIEW_ENV\" --preview-repository \"$PREVIEW_REPOSITORY\" --preview-number \"$PREVIEW_NUMBER\" --preview-branch \"$PREVIEW_BRANCH\" --preview-commit \"$PREVIEW_COMMIT\" --preview-generation \"$PREVIEW_GENERATION\" --no-interaction --yes destroy\n")
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

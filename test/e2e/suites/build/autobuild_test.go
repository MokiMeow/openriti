// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive
	. "github.com/onsi/gomega"    //nolint:revive
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openriti-platform/openriti/internal/openriti-api/api/gen"
	"github.com/openriti-platform/openriti/test/e2e/framework"
)

const (
	controlPlaneNs    = "openriti-control-plane"
	webhookSecretName = "git-webhook-secrets"
	webhookSecretKey  = "github-secret"
)

// assertAutoBuild plays the part of GitHub: it pushes a commit to the in-cluster
// Gitea, then sends the API the push event GitHub would send, signed with the
// shared webhook secret.
func assertAutoBuild() {
	spec := buildSpec{
		component:    componentAutoBuild,
		componentTyp: "deployment/service",
		workflow:     "dockerfile-builder",
		repoName:     sampleWorkloadsRepo,
		appPath:      "/service-go-greeter",
		dockerfile:   "/service-go-greeter/Dockerfile",
		endpoint:     "greeter-api",
		assertReach:  true,
	}
	gitURL := framework.GiteaRepoCloneURL(giteaNamespace, spec.repoName)

	By("ensuring the GitHub webhook secret exists")
	secret := ensureWebhookSecret()

	By("applying a Component with autoBuild enabled")
	output, err := framework.KubectlApplyLiteral(kubeContext, autoBuildComponentYAML(
		spec.component, spec.componentTyp, spec.workflow, gitURL, spec.appPath, spec.dockerfile))
	Expect(err).NotTo(HaveOccurred(), "failed to apply component: %s", output)

	By("pushing a commit under the component's appPath")
	changedFile := strings.TrimPrefix(spec.appPath, "/") + "/.autobuild-trigger"
	Expect(framework.PushFile(wpCtx(), giteaNamespace, spec.repoName, "main",
		changedFile, []byte(buildRunID), "e2e: trigger autobuild")).To(Succeed())
	commit, err := framework.BranchHeadCommit(wpCtx(), giteaNamespace, spec.repoName, "main")
	Expect(err).NotTo(HaveOccurred())

	By("rejecting a push event with an invalid signature")
	push := githubPushEvent(gitURL, "main", commit, changedFile)
	// Retried because the API can take a moment to see a newly created secret.
	Eventually(func(g Gomega) {
		resp := sendGitHubPush(g, push, "not-the-webhook-secret")
		g.Expect(resp.StatusCode()).To(Equal(http.StatusUnauthorized), "body: %s", string(resp.Body))
	}, time.Minute, 2*time.Second).Should(Succeed())
	Expect(workflowRunNames(Default, spec.component)).To(BeEmpty(), "an unauthenticated push started a build")

	By("accepting the signed push event and triggering one build")
	// Retried until the API sees the new Component. It stops at the first
	// delivery that triggers a build, so a retry cannot start a second one.
	Eventually(func(g Gomega) {
		event := deliverGitHubPush(g, push, secret)
		g.Expect(event.TriggeredBuilds).To(Equal(1))
		g.Expect(event.AffectedComponents).To(HaveValue(ConsistOf(cpNs + "/" + spec.component)))
	}, time.Minute, 2*time.Second).Should(Succeed())

	// Checked after the matching push, which proves the API can see the
	// Component. Before that, "no build" could just mean "not found yet".
	By("ignoring pushes to another branch or outside the appPath")
	for _, ignored := range [][]byte{
		githubPushEvent(gitURL, "not-main", commit, changedFile),
		githubPushEvent(gitURL, "main", commit, "service-go-reading-list/main.go"),
	} {
		Expect(deliverGitHubPush(Default, ignored, secret).TriggeredBuilds).To(BeZero(),
			"unexpected build for push: %s", string(ignored))
	}

	By("the only WorkflowRun builds the pushed commit")
	runs := workflowRunNames(Default, spec.component)
	Expect(runs).To(HaveLen(1))
	Eventually(func(g Gomega) {
		framework.AssertJsonpathEquals(g, kubeContext, cpNs, "workflowrun", runs[0],
			"{.spec.workflow.parameters.repository.revision.commit}", commit)
	}, time.Minute, 2*time.Second).Should(Succeed())

	assertDeployableBuildRun(spec, runs[0])
}

// ensureWebhookSecret returns the GitHub webhook secret the API validates
// against. An existing secret is reused, because the name is fixed and the
// cluster may already be configured; otherwise one is created for this spec.
func ensureWebhookSecret() string {
	encoded, err := framework.Kubectl(kubeContext, "get", "secret", webhookSecretName,
		"-n", controlPlaneNs, "--ignore-not-found",
		"-o", fmt.Sprintf("jsonpath={.data.%s}", webhookSecretKey))
	Expect(err).NotTo(HaveOccurred(), "failed to look up the webhook secret")
	if encoded = strings.TrimSpace(encoded); encoded != "" {
		value, err := base64.StdEncoding.DecodeString(encoded)
		Expect(err).NotTo(HaveOccurred(), "failed to decode the webhook secret")
		return string(value)
	}

	random := make([]byte, 32)
	_, err = rand.Read(random)
	Expect(err).NotTo(HaveOccurred())
	value := hex.EncodeToString(random)
	output, err := framework.KubectlApplyLiteral(kubeContext, mustYAMLDocs(&corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: kubernetesAPIVerV1, Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: webhookSecretName, Namespace: controlPlaneNs},
		StringData: map[string]string{webhookSecretKey: value},
	}))
	Expect(err).NotTo(HaveOccurred(), "failed to create the webhook secret: %s", output)
	DeferCleanup(func() {
		_, _ = framework.Kubectl(kubeContext, "delete", "secret", webhookSecretName,
			"-n", controlPlaneNs, "--ignore-not-found")
	})
	return value
}

// githubPushEvent returns the parts of a GitHub push payload that autobuild reads.
func githubPushEvent(cloneURL, branch, commit, modifiedPath string) []byte {
	body, err := json.Marshal(map[string]any{
		"ref":        "refs/heads/" + branch,
		"after":      commit,
		"repository": map[string]any{"clone_url": cloneURL},
		"commits":    []any{map[string]any{"modified": []string{modifiedPath}}},
	})
	Expect(err).NotTo(HaveOccurred())
	return body
}

// sendGitHubPush posts a push event signed with secret. Like GitHub, it sends no
// bearer token: the signature is the only authentication.
func sendGitHubPush(g Gomega, body []byte, secret string) *gen.HandleAutoBuildResp {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	client, err := gen.NewClientWithResponses(apiBaseURL(),
		gen.WithHTTPClient(&http.Client{Timeout: 30 * time.Second}))
	g.Expect(err).NotTo(HaveOccurred())
	resp, err := client.HandleAutoBuildWithBodyWithResponse(context.Background(),
		&gen.HandleAutoBuildParams{XHubSignature256: &signature}, "application/json", bytes.NewReader(body))
	g.Expect(err).NotTo(HaveOccurred())
	return resp
}

// deliverGitHubPush sends a push event and requires the API to accept it.
func deliverGitHubPush(g Gomega, body []byte, secret string) *gen.WebhookEventResponse {
	resp := sendGitHubPush(g, body, secret)
	g.Expect(resp.StatusCode()).To(Equal(http.StatusOK), "body: %s", string(resp.Body))
	g.Expect(resp.JSON200).NotTo(BeNil())
	return resp.JSON200
}

func workflowRunNames(g Gomega, component string) []string {
	out, err := framework.Kubectl(kubeContext, "get", "workflowrun", "-n", cpNs,
		"-l", "openriti.dev/component="+component,
		"-o", "jsonpath={.items[*].metadata.name}")
	g.Expect(err).NotTo(HaveOccurred(), "failed to list WorkflowRuns: %s", out)
	return strings.Fields(out)
}

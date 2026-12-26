// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"

	coreV1 "k8s.io/api/core/v1"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sclientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/Obmondo/clusteraid/pkg/constants"
)

// maxLoggedError keeps one error to a few lines on screen.
const maxLoggedError = 300

// LastLoggedError returns the newest error in the JSON logs of the pods with these labels, or ""
// when there's none. It reads the cluster KUBECONFIG points at.
func LastLoggedError(ctx context.Context, namespace, labels string) (string, error) {
	restConfig, err := clientcmd.BuildConfigFromFlags("", os.Getenv(constants.EnvNameKubeconfig))
	if err != nil {
		return "", fmt.Errorf("reading the kubeconfig: %w", err)
	}
	clientset, err := k8sclientset.NewForConfig(restConfig)
	if err != nil {
		return "", fmt.Errorf("creating the Kubernetes client: %w", err)
	}
	return lastLoggedError(ctx, clientset, namespace, labels)
}

func lastLoggedError(ctx context.Context, clientset k8sclientset.Interface, namespace, labels string) (string, error) {
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metaV1.ListOptions{LabelSelector: labels})
	if err != nil {
		return "", fmt.Errorf("listing the pods: %w", err)
	}

	newest := loggedError{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		for _, container := range containerStatuses(pod) {
			lineLimit, byteLimit := int64(500), int64(1<<20)
			logs, err := clientset.CoreV1().Pods(namespace).GetLogs(pod.Name, &coreV1.PodLogOptions{
				Container: container.Name, TailLines: &lineLimit, LimitBytes: &byteLimit,
			}).DoRaw(ctx)
			if err != nil {
				continue // A container that never started has none.
			}
			if last := lastErrorLine(logs); last.at > newest.at {
				newest = last
			}
		}
	}
	return newest.text, nil
}

// loggedError is an error line. Its RFC3339 times sort as text.
type loggedError struct{ at, text string }

func lastErrorLine(logs []byte) loggedError {
	last := loggedError{}
	scanner := bufio.NewScanner(bytes.NewReader(logs))
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		var line struct {
			Level   string `json:"level"`
			At      string `json:"ts"`
			Message string `json:"msg"`
			Error   string `json:"error"`
		}
		if json.Unmarshal(scanner.Bytes(), &line) != nil || line.Level != "error" || line.At < last.at {
			continue
		}
		text := []rune(joinNonEmpty(": ", line.Message, line.Error))
		if len(text) > maxLoggedError {
			text = append(text[:maxLoggedError], '…')
		}
		last = loggedError{line.At, string(text)}
	}
	return last
}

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
			for _, options := range containerLogOptions(container) {
				logs, err := clientset.CoreV1().Pods(namespace).GetLogs(pod.Name, options).DoRaw(ctx)
				if err != nil {
					continue // A container that never started has none.
				}
				if last := lastErrorLine(logs); last.text != "" && !newest.after(last) {
					newest = last
				}
			}
		}
	}
	return newest.text, nil
}

// containerLogOptions are the logs to read of a container: its current run, and the one before if
// it restarted. A restore that failed is often started again by then, and the new run hasn't
// logged why yet.
func containerLogOptions(container coreV1.ContainerStatus) []*coreV1.PodLogOptions {
	lineLimit, byteLimit := int64(500), int64(1<<20)
	options := []*coreV1.PodLogOptions{{Container: container.Name, TailLines: &lineLimit, LimitBytes: &byteLimit}}
	if container.RestartCount > 0 || container.LastTerminationState.Terminated != nil {
		options = append(options,
			&coreV1.PodLogOptions{Container: container.Name, Previous: true, TailLines: &lineLimit, LimitBytes: &byteLimit})
	}
	return options
}

// loggedError is an error line. Its RFC3339 times sort as text. fatal is Postgres's own FATAL or
// PANIC, which says why it stopped: the errors CNPG logs after it only say that it did.
type loggedError struct {
	at, text string
	fatal    bool
}

// after reports whether e is the better reason to show than other.
func (e loggedError) after(other loggedError) bool {
	if e.fatal != other.fatal {
		return e.fatal
	}
	return e.at > other.at
}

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
			// Record is a line Postgres logged, as CNPG passes it on.
			Record struct {
				Severity string `json:"error_severity"`
				Message  string `json:"message"`
			} `json:"record"`
		}
		if json.Unmarshal(scanner.Bytes(), &line) != nil {
			continue
		}
		found := loggedError{at: line.At}
		switch {
		case line.Record.Severity == "FATAL" || line.Record.Severity == "PANIC":
			found.text, found.fatal = "Postgres: "+line.Record.Message, true
		case line.Level == "error":
			found.text = joinNonEmpty(": ", line.Message, line.Error)
		default:
			continue
		}
		if last.after(found) {
			continue
		}
		if text := []rune(found.text); len(text) > maxLoggedError {
			found.text = string(append(text[:maxLoggedError], '…'))
		}
		last = found
	}
	return last
}

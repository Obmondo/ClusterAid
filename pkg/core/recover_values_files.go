// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"os"
	"path"
	"strings"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/utils"
)

// missingValuesFilesFn lists the databases whose values file isn't in the kubeaid-config clone.
// Tests replace it.
var missingValuesFilesFn = func(databases []backedUpDatabase) []backedUpDatabase {
	return missingValuesFiles(utils.GetClusterDir(), databases)
}

func missingValuesFiles(clusterDir string, databases []backedUpDatabase) []backedUpDatabase {
	var missing []backedUpDatabase
	for _, database := range databases {
		// Any other problem with the file is for the edit to report.
		if _, err := os.Stat(path.Join(clusterDir, appValuesFile(database))); os.IsNotExist(err) {
			missing = append(missing, database)
		}
	}
	return missing
}

// valuesFilesRefusal says why databases can't be restored without their values files, where the
// recovery settings go, or "".
func valuesFilesRefusal(databases []backedUpDatabase) string {
	missing := missingValuesFilesFn(databases)
	if len(missing) == 0 {
		return ""
	}
	var names, files []string
	for _, database := range missing {
		names = append(names, database.instance)
		files = append(files, "\n    "+path.Base(appValuesFile(database)))
	}
	subject, object := "values file", "it"
	if len(missing) > 1 {
		subject, object = "values files", "them"
	}
	folder := path.Join("k8s", config.ParsedGeneralConfig.Forks.KubeaidConfigFork.Directory, "argocd-apps")
	return "kubeaid-config has no " + subject + " for " + strings.Join(names, " and ") + ", so recover can't restore " +
		object + ". Nothing was changed.\n  Missing in " + folder + ":" + strings.Join(files, "")
}

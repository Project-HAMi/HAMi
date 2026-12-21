/*
Copyright 2026 The HAMi Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package utils

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestE2ERunLabels(t *testing.T) {
	t.Setenv("HAMI_E2E_RUN", "")
	require.Empty(t, E2ERunLabels())

	t.Setenv("HAMI_E2E_RUN", "12-304-1-0")
	first := E2ERunLabels()
	require.Equal(t, "shared-gpu", first["hami.io/e2e-runner"])
	t.Setenv("HAMI_E2E_RUN", "12-304-2-0")
	require.Equal(t, "12-304-2-0", E2ERunLabels()["hami.io/e2e-run"])
	require.Equal(t, "12-304-1-0", first["hami.io/e2e-run"])
}

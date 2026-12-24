package lab

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestApprovalLinkOf(t *testing.T) {
	const link = "https://muster.example.org:8443/approvals/G5MBB5PQODJ26DQGGDBQE2OWCM"
	require.Equal(t, link, approvalLinkOf(errors.New("x_connector-manager_create_connector failed: approval_required: Approve or decline at "+link+" then run the tool again.")))
	require.Empty(t, approvalLinkOf(errors.New("forbidden: see "+link)))
	require.Empty(t, approvalLinkOf(nil))
}

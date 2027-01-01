package lab

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	apiv1 "github.com/giantswarm/agentlab/internal/kagent/gen/kagent/api/v1"
)

func TestKagentCreateSessionWorkspaceWireFormat(t *testing.T) {
	request, err := proto.Marshal(&apiv1.CreateSessionRequest{
		VolumeSource:   &apiv1.SessionVolumeSource{},
		AdmissionToken: "workspace-grant",
	})
	require.NoError(t, err)

	var fields []protowire.Number
	for len(request) > 0 {
		number, wireType, size := protowire.ConsumeField(request)
		require.Positive(t, size)
		require.Equal(t, protowire.BytesType, wireType)
		fields = append(fields, number)
		request = request[size:]
	}
	require.ElementsMatch(t, []protowire.Number{10002, 10003}, fields)
}

package functional

import (
	"testing"

	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"

	"go-smilo/src/blockchain/regression/src/container"
)

var dockerNetwork *container.DockerNetwork

func TestTendermint(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Tendermint Test Suite")
}

var _ = BeforeSuite(func() {
	var err error
	dockerNetwork, err = container.NewDockerNetwork()
	Expect(err).To(BeNil())
})

var _ = AfterSuite(func() {
	Expect(dockerNetwork.Remove()).To(BeNil())
})

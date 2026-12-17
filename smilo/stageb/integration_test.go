package stageb_test

import (
	"os"
	"testing"

	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"

	"go-smilo/src/blockchain/regression/src/container"
)

// The specs of stage B of ZBFT are a package of their own: they run for minutes (a term of the chain, real proofs) and the package of the
// other Smilo specs has a time limit which they would push over.
var dockerNetwork *container.DockerNetwork

func TestSmiloZBFTStageB(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Smilo ZBFT Stage B Test Suite")
}

var _ = BeforeSuite(func() {
	var err error
	dockerNetwork, err = container.NewDockerNetwork()
	Expect(err).To(BeNil())
})

var _ = AfterSuite(func() {
	if shared != nil { // the proving keys are large
		os.RemoveAll(shared.dir)
	}
	err := dockerNetwork.Remove()
	Expect(err).To(BeNil())
})

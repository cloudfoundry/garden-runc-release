package nerd_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	apievents "github.com/containerd/containerd/api/events"
	containersapi "github.com/containerd/containerd/api/services/containers/v1"
	tasksapi "github.com/containerd/containerd/api/services/tasks/v1"
	tasktypes "github.com/containerd/containerd/api/types/task"
	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/oci"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"
	"github.com/onsi/gomega/gexec"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"

	"code.cloudfoundry.org/guardian/metrics"
	"code.cloudfoundry.org/guardian/rundmc/runcontainerd"
	"code.cloudfoundry.org/guardian/rundmc/runcontainerd/nerd"
	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagertest"
)

type fixtureContainersServer struct {
	containersapi.UnimplementedContainersServer
	created chan *containersapi.Container
	stored  *containersapi.Container
}

func (rpc *fixtureContainersServer) Create(_ context.Context, request *containersapi.CreateContainerRequest) (*containersapi.CreateContainerResponse, error) {
	rpc.stored = request.Container
	rpc.created <- request.Container
	return &containersapi.CreateContainerResponse{Container: request.Container}, nil
}

func (rpc *fixtureContainersServer) Get(context.Context, *containersapi.GetContainerRequest) (*containersapi.GetContainerResponse, error) {
	return &containersapi.GetContainerResponse{Container: rpc.stored}, nil
}

func (rpc *fixtureContainersServer) Update(_ context.Context, request *containersapi.UpdateContainerRequest) (*containersapi.UpdateContainerResponse, error) {
	rpc.stored = request.Container
	return &containersapi.UpdateContainerResponse{Container: request.Container}, nil
}

// peaInputTasksServer is a TaskService fixture that never runs a host process.
type peaInputTasksServer struct {
	tasksapi.UnimplementedTasksServer
	created chan *tasksapi.CreateTaskRequest
	closed  chan *tasksapi.CloseIORequest
	killed  atomic.Bool
}

func (rpc *peaInputTasksServer) Create(_ context.Context, request *tasksapi.CreateTaskRequest) (*tasksapi.CreateTaskResponse, error) {
	rpc.created <- request
	return &tasksapi.CreateTaskResponse{ContainerID: request.ContainerID, Pid: ^uint32(0)}, nil
}

func (rpc *peaInputTasksServer) Start(context.Context, *tasksapi.StartRequest) (*tasksapi.StartResponse, error) {
	return &tasksapi.StartResponse{Pid: ^uint32(0)}, nil
}

func (rpc *peaInputTasksServer) CloseIO(_ context.Context, request *tasksapi.CloseIORequest) (*emptypb.Empty, error) {
	rpc.closed <- request
	return &emptypb.Empty{}, nil
}

func (rpc *peaInputTasksServer) Delete(context.Context, *tasksapi.DeleteTaskRequest) (*tasksapi.DeleteResponse, error) {
	return &tasksapi.DeleteResponse{}, nil
}

func (rpc *peaInputTasksServer) Wait(context.Context, *tasksapi.WaitRequest) (*tasksapi.WaitResponse, error) {
	return &tasksapi.WaitResponse{}, nil
}

func (rpc *peaInputTasksServer) Kill(context.Context, *tasksapi.KillRequest) (*emptypb.Empty, error) {
	// Cleanup signals only this fake RPC, never the synthetic host PID.
	rpc.killed.Store(true)
	return &emptypb.Empty{}, nil
}

func (rpc *peaInputTasksServer) Get(_ context.Context, request *tasksapi.GetRequest) (*tasksapi.GetResponse, error) {
	processStatus := tasktypes.Status_CREATED
	if rpc.killed.Load() {
		processStatus = tasktypes.Status_STOPPED
	}
	return &tasksapi.GetResponse{Process: &tasktypes.Process{
		ContainerID: request.ContainerID, ID: request.ContainerID, Pid: ^uint32(0), Status: processStatus,
	}}, nil
}

func TestNerdPeaCloseIOFollowsInputCompletion(t *testing.T) {
	testNerdPeaInputCompletion(t, false)
}

func TestNerdTerminalPeaInputCompletionKeepsConsole(t *testing.T) {
	testNerdPeaInputCompletion(t, true)
}

func testNerdPeaInputCompletion(t *testing.T, terminal bool) {
	t.Helper()
	dir := t.TempDir()
	listener, err := net.Listen("unix", filepath.Join(dir, "containerd.sock"))
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	defer server.Stop()
	rpc := &peaInputTasksServer{created: make(chan *tasksapi.CreateTaskRequest, 1), closed: make(chan *tasksapi.CloseIORequest, 2)}
	containersapi.RegisterContainersServer(server, &fixtureContainersServer{created: make(chan *containersapi.Container, 1)})
	tasksapi.RegisterTasksServer(server, rpc)
	go func() { _ = server.Serve(listener) }()
	c, err := client.New(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(namespaces.WithNamespace(context.Background(), "pea-input"), 5*time.Second)
	defer cancel()
	ctx = leases.WithLease(ctx, "fixture-no-lease")
	log := lagertest.NewTestLogger("pea-input")
	n := nerd.New(c, ctx, dir, metrics.NewMetricsProvider(log, dir))
	input, writer := io.Pipe()
	defer input.Close()
	defer writer.Close()
	spec := &specs.Spec{Process: &specs.Process{Args: []string{"/unused"}, Terminal: terminal}, Annotations: map[string]string{"container-type": "pea", "sandbox-container": "parent"}}
	if err := n.Create(log, "child", spec, 0, 0, func() (io.Reader, io.Writer, io.Writer) { return input, nil, nil }); err != nil {
		t.Fatal(err)
	}
	defer func() {
		// Also unblock the supplied reader on a failed assertion before releasing
		// the cached cio workers. This fixture never signals a host process.
		_ = input.Close()
		if err := n.Delete(log, "child"); err != nil {
			t.Error(err)
		}
	}()
	request := <-rpc.created
	// A real FIFO endpoint permits cio's final write without requiring a shim.
	fifo, err := os.OpenFile(request.Stdin, os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fifo.Close()
	if err := n.Start(log, "child"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-rpc.closed:
		t.Fatal("CloseIO preceded supplied stdin completion")
	case <-time.After(50 * time.Millisecond):
	}
	if _, err := io.WriteString(writer, "last bytes"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if terminal {
		b := make([]byte, 10)
		if _, err := io.ReadFull(fifo, b); err != nil || string(b) != "last bytes" {
			t.Fatalf("final terminal FIFO bytes = %q, %v", b, err)
		}
		select {
		case <-rpc.closed:
			t.Fatal("terminal stdin completion closed the bidirectional console")
		case <-time.After(50 * time.Millisecond):
		}
		return
	}
	select {
	case closed := <-rpc.closed:
		if !closed.Stdin || closed.ContainerID != "child" {
			t.Fatalf("CloseIO request = %+v", closed)
		}
	case <-ctx.Done():
		t.Fatal("CloseIO did not follow supplied stdin completion")
	}
	b := make([]byte, 10)
	if _, err := io.ReadFull(fifo, b); err != nil || string(b) != "last bytes" {
		t.Fatalf("final FIFO bytes = %q, %v", b, err)
	}
}

var randomGenerator *rand.Rand
var _ = Describe("Nerd", func() {
	var (
		testLogger    lager.Logger
		cnerd         *nerd.Nerd
		containerID   string
		processID     string
		fifoDir       string
		initProcessIO func() (io.Reader, io.Writer, io.Writer)
		processIO     func() (io.Reader, io.Writer, io.Writer, bool)
		stdin         io.Reader
		stdout        io.Writer
		stderr        io.Writer
		spec          *specs.Spec
		mp            *metrics.MetricsProvider
	)

	const (
		maximusUID = 5000
		maximusGID = 5000
	)

	BeforeEach(func() {
		randomGenerator = rand.New(rand.NewSource(time.Now().UnixNano()))
		containerID = fmt.Sprintf("test-container-%s", randomString(10))
		processID = fmt.Sprintf("test-process-%s", randomString(10))
		stdout = gbytes.NewBuffer()
		stderr = gbytes.NewBuffer()
		stdin = nil
		initProcessIO = func() (io.Reader, io.Writer, io.Writer) {
			return stdin, stdout, stderr
		}
		processIO = func() (io.Reader, io.Writer, io.Writer, bool) {
			return stdin, stdout, stderr, false
		}
		testLogger = lagertest.NewTestLogger("nerd-test")

		mp = metrics.NewMetricsProvider(testLogger, fifoDir)

		var err error
		fifoDir, err = os.MkdirTemp("", "nerd-fifo")
		Expect(err).NotTo(HaveOccurred())
	})

	JustBeforeEach(func() {
		cnerd = nerd.New(containerdClient, containerdContext, fifoDir, mp)
	})

	AfterEach(func() {
		Expect(os.RemoveAll(fifoDir)).To(Succeed())
		if spec != nil && spec.Root != nil {
			Expect(os.RemoveAll(filepath.Dir(spec.Root.Path))).To(Succeed())
		}
	})

	Describe("Create", func() {
		AfterEach(func() {
			cnerd.Delete(testLogger, containerID)
		})

		It("creates the containerd container by id", func() {
			spec = generateSpec(containerdContext, containerdClient, containerID)
			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())

			containers := listContainers(testConfig.CtrBin, testConfig.Socket)
			Expect(containers).To(ContainSubstring(containerID))
		})

		It("starts an init process in the container", func() {
			spec = generateSpec(containerdContext, containerdClient, containerID)
			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())
			Expect(cnerd.Start(testLogger, containerID)).To(Succeed())

			processes := listProcesses(testConfig.CtrBin, testConfig.Socket, containerID)
			// init processes look like this in ctr:
			// PID    INFO
			// 12345  -
			Expect(processes).To(MatchRegexp(`\d+\s+-`))
		})

		It("adds the annotations as labels", func() {
			spec = generateSpec(containerdContext, containerdClient, containerID)
			spec.Annotations = map[string]string{"hello": "world", "goodbye": "potato"}

			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())
			Expect(containerLabels(testConfig.CtrBin, testConfig.Socket, containerID)).To(HaveKeyWithValue("hello", "world"))
			Expect(containerLabels(testConfig.CtrBin, testConfig.Socket, containerID)).To(HaveKeyWithValue("goodbye", "potato"))
		})

		It("writes stdout", func() {
			spec = generateSpec(containerdContext, containerdClient, containerID)
			spec.Process.Args = []string{"/bin/sh", "-c", "echo hi && sleep 60"}
			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())
			Expect(cnerd.Start(testLogger, containerID)).To(Succeed())
			Eventually(stdout, "30s").Should(gbytes.Say("hi"))
		})

		It("writes stderr", func() {
			spec = generateSpec(containerdContext, containerdClient, containerID)
			spec.Process.Args = []string{"/bin/sh", "-c", "echo hi 1>&2 && sleep 60"}
			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())
			Expect(cnerd.Start(testLogger, containerID)).To(Succeed())
			Eventually(stderr, "30s").Should(gbytes.Say("hi"))
		})

		It("reads from stdin", func() {
			stdin = bytes.NewBufferString("hi")
			spec = generateSpec(containerdContext, containerdClient, containerID)
			spec.Process.Args = []string{"/bin/sh", "-c", "cat && sleep 60"}
			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())
			Expect(cnerd.Start(testLogger, containerID)).To(Succeed())
			Eventually(stdout, "30s").Should(gbytes.Say("hi"))
		})

		It("removes the container metadata when the init process cannot be created", func() {
			spec = generateSpec(containerdContext, containerdClient, containerID)
			spec.Process.Args = []string{"/command-does-not-exist"}
			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).NotTo(Succeed())

			containers := listContainers(testConfig.CtrBin, testConfig.Socket)
			Expect(containers).NotTo(ContainSubstring(containerID))
		})
	})

	Describe("Spec", func() {
		AfterEach(func() {
			cnerd.Delete(testLogger, containerID)
		})

		It("returns the container spec", func() {
			spec = generateSpec(containerdContext, containerdClient, containerID)
			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())

			actualSpec, err := cnerd.Spec(testLogger, containerID)
			Expect(err).NotTo(HaveOccurred())
			Expect(actualSpec).To(Equal(spec))
		})

		It("fails when container id not found", func() {
			_, err := cnerd.Spec(testLogger, "notAContainerId")
			Expect(err).To(MatchError("container notAContainerId not found"))
		})

		It("returns the container spec after its task has been deleted", func() {
			spec = generateSpec(containerdContext, containerdClient, containerID)
			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())
			Expect(cnerd.Delete(testLogger, containerID)).To(Succeed())

			actualSpec, err := cnerd.Spec(testLogger, containerID)
			Expect(err).NotTo(HaveOccurred())
			Expect(actualSpec).To(Equal(spec))
			Expect(cnerd.RemoveBundle(testLogger, containerID)).To(Succeed())
		})
	})

	Describe("Exec", func() {
		JustBeforeEach(func() {
			spec = generateSpec(containerdContext, containerdClient, containerID)
			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())
			Expect(cnerd.Start(testLogger, containerID)).To(Succeed())
		})

		AfterEach(func() {
			cnerd.Delete(testLogger, containerID)
		})

		It("execs a process in the container", func() {
			processSpec := &specs.Process{
				Args: []string{"/bin/sleep", "30"},
				Cwd:  "/",
			}

			proc, err := cnerd.Exec(testLogger, containerID, processID, processSpec, processIO)
			Expect(err).NotTo(HaveOccurred())
			Expect(proc.ID()).To(Equal(processID))

			containers := listProcesses(testConfig.CtrBin, testConfig.Socket, containerID)
			Expect(containers).To(ContainSubstring(processID))
		})

		It("removes an exec process that fails to start", func() {
			processSpec := &specs.Process{
				Args: []string{"/command-does-not-exist"},
				Cwd:  "/",
			}

			_, err := cnerd.Exec(testLogger, containerID, processID, processSpec, processIO)
			Expect(err).To(HaveOccurred())

			_, err = cnerd.GetProcess(testLogger, containerID, processID)
			Expect(err).To(MatchError(runcontainerd.ProcessNotFoundError{Handle: containerID, ID: processID}))
		})

		Describe("process IO", func() {
			It("reads from stdin", func() {
				processSpec := &specs.Process{
					Args: []string{"/bin/cat", "/proc/self/fd/0"},
					Cwd:  "/",
				}

				stdout := gbytes.NewBuffer()
				processIO = func() (io.Reader, io.Writer, io.Writer, bool) {
					stdin := gbytes.BufferWithBytes([]byte("hello nerd"))
					stdout := io.MultiWriter(stdout, GinkgoWriter)

					return stdin, stdout, nil, false
				}

				_, err := cnerd.Exec(testLogger, containerID, processID, processSpec, processIO)
				Expect(err).NotTo(HaveOccurred())
				Eventually(stdout).Should(gbytes.Say("hello nerd"))
			})

			It("reads stdin that is written well after the process has started", func() {
				processSpec := &specs.Process{
					Args: []string{"/bin/cat"},
					Cwd:  "/",
				}

				pr, pw := io.Pipe()
				stdout := gbytes.NewBuffer()
				processIO = func() (io.Reader, io.Writer, io.Writer, bool) {
					return pr, io.MultiWriter(stdout, GinkgoWriter), nil, false
				}

				_, err := cnerd.Exec(testLogger, containerID, processID, processSpec, processIO)
				Expect(err).NotTo(HaveOccurred())

				// Stdin must only be written after CloseIO(WithStdinCloser) succeeded.
				Eventually(testLogger.(*lagertest.TestLogger).LogMessages).Should(ContainElement(ContainSubstring("closed-stdin")))
				Expect(testLogger.(*lagertest.TestLogger).LogMessages()).NotTo(ContainElement(ContainSubstring("failed-closing-stdin")))
				time.Sleep(3 * time.Second)
				_, werr := pw.Write([]byte("late data"))
				Expect(werr).NotTo(HaveOccurred())
				pw.Close()
				Eventually(stdout, "10s").Should(gbytes.Say("late data"))
			})

			It("delivers preloaded stdin to a process that waits before reading it", func() {
				processSpec := &specs.Process{
					Args: []string{"/bin/sh", "-c", "sleep 3; cat"},
					Cwd:  "/",
				}

				stdout := gbytes.NewBuffer()
				processIO = func() (io.Reader, io.Writer, io.Writer, bool) {
					stdin := bytes.NewBufferString("preloaded data")
					return stdin, io.MultiWriter(stdout, GinkgoWriter), nil, false
				}

				_, err := cnerd.Exec(testLogger, containerID, processID, processSpec, processIO)
				Expect(err).NotTo(HaveOccurred())
				// CloseIO must succeed before the process (sleeping 3s) starts reading stdin.
				Eventually(testLogger.(*lagertest.TestLogger).LogMessages, "2s").Should(ContainElement(ContainSubstring("closed-stdin")))
				Expect(testLogger.(*lagertest.TestLogger).LogMessages()).NotTo(ContainElement(ContainSubstring("failed-closing-stdin")))
				Eventually(stdout, "10s").Should(gbytes.Say("preloaded data"))
			})

			It("writes to stdout", func() {
				processSpec := &specs.Process{
					Args: []string{"/bin/echo", "hello nerd"},
					Cwd:  "/",
				}

				stdout := gbytes.NewBuffer()
				processIO = func() (io.Reader, io.Writer, io.Writer, bool) {
					stdout := io.MultiWriter(stdout, GinkgoWriter)
					return nil, stdout, nil, false
				}

				_, err := cnerd.Exec(testLogger, containerID, processID, processSpec, processIO)
				Expect(err).NotTo(HaveOccurred())
				Eventually(stdout).Should(gbytes.Say("hello nerd"))
			})

			It("writes to stderr", func() {
				processSpec := &specs.Process{
					Args: []string{"/bin/cat", "notafile.txt"},
					Cwd:  "/",
				}

				stderr := gbytes.NewBuffer()
				processIO = func() (io.Reader, io.Writer, io.Writer, bool) {
					stderr := io.MultiWriter(stderr, GinkgoWriter)
					return nil, nil, stderr, false
				}

				_, err := cnerd.Exec(testLogger, containerID, processID, processSpec, processIO)
				Expect(err).NotTo(HaveOccurred())
				Eventually(stderr).Should(gbytes.Say("No such file"))
			})

			It("has access to a pseudo terminal", func() {
				processSpec := &specs.Process{
					Args: []string{"/bin/test", "-t", "1"},
					Cwd:  "/",
				}

				processIO = func() (io.Reader, io.Writer, io.Writer, bool) {
					return nil, nil, nil, true
				}

				proc, err := cnerd.Exec(testLogger, containerID, processID, processSpec, processIO)
				Expect(err).NotTo(HaveOccurred())

				exitCode, err := proc.Wait()
				Expect(err).NotTo(HaveOccurred())
				Expect(exitCode).To(BeZero())
			})
		})
	})

	Describe("Wait", func() {
		JustBeforeEach(func() {
			spec = generateSpec(containerdContext, containerdClient, containerID)
			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())
			Expect(cnerd.Start(testLogger, containerID)).To(Succeed())

			processSpec := &specs.Process{
				Args: []string{"/bin/sh", "-c", "exit 17"},
				Cwd:  "/",
			}

			_, err := cnerd.Exec(testLogger, containerID, processID, processSpec, processIO)
			Expect(err).NotTo(HaveOccurred())
		})

		AfterEach(func() {
			cnerd.Delete(testLogger, containerID)
		})

		It("succeeds", func() {
			proc, err := cnerd.GetProcess(testLogger, containerID, processID)
			Expect(err).NotTo(HaveOccurred())
			_, err = proc.Wait()
			Expect(err).NotTo(HaveOccurred())
		})

		It("returns the exit code", func() {
			proc, err := cnerd.GetProcess(testLogger, containerID, processID)
			Expect(err).NotTo(HaveOccurred())
			exitCode, err := proc.Wait()
			Expect(err).NotTo(HaveOccurred())
			Expect(exitCode).To(Equal(17))
		})

		It("allows you to call Wait more than once", func() {
			proc, err := cnerd.GetProcess(testLogger, containerID, processID)
			Expect(err).NotTo(HaveOccurred())
			_, err = proc.Wait()
			Expect(err).NotTo(HaveOccurred())

			_, err = proc.Wait()
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Describe("Signal", func() {
		JustBeforeEach(func() {
			spec = generateSpec(containerdContext, containerdClient, containerID)
			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())
			Expect(cnerd.Start(testLogger, containerID)).To(Succeed())
			stdoutBuffer := gbytes.NewBuffer()
			processIO = func() (io.Reader, io.Writer, io.Writer, bool) {
				return nil, stdoutBuffer, nil, false
			}

			processSpec := &specs.Process{
				Args: []string{"/bin/sh", "-c", `
					trap 'exit 42' TERM

					while true; do
					  echo 'sleeping'
					  sleep 1
					done
				`},
				Cwd: "/",
			}

			_, err := cnerd.Exec(testLogger, containerID, processID, processSpec, processIO)
			Expect(err).NotTo(HaveOccurred())

			Eventually(stdoutBuffer).Should(gbytes.Say("sleeping"))
		})

		AfterEach(func() {
			cnerd.Delete(testLogger, containerID)
		})

		It("should forward signals to the process", func() {
			proc, err := cnerd.GetProcess(testLogger, containerID, processID)
			Expect(err).NotTo(HaveOccurred())

			Expect(proc.Signal(syscall.SIGTERM)).To(Succeed())

			status := make(chan int)
			go func() {
				exit, err := proc.Wait()
				Expect(err).NotTo(HaveOccurred())
				status <- exit
			}()

			Eventually(status, 5*time.Second).Should(Receive(BeEquivalentTo(42)))
		})
	})

	Describe("GetProcess", func() {
		JustBeforeEach(func() {
			spec = generateSpec(containerdContext, containerdClient, containerID)
			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())
			Expect(cnerd.Start(testLogger, containerID)).To(Succeed())

			processSpec := &specs.Process{
				Args: []string{"/bin/sleep", "30"},
				Cwd:  "/",
			}

			_, err := cnerd.Exec(testLogger, containerID, processID, processSpec, processIO)
			Expect(err).NotTo(HaveOccurred())
		})

		AfterEach(func() {
			cnerd.Delete(testLogger, containerID)
		})

		It("execs a process in the container", func() {
			proc, err := cnerd.GetProcess(testLogger, containerID, processID)
			Expect(err).NotTo(HaveOccurred())

			Expect(proc.ID()).To(Equal(processID))
		})

		Context("when the container does not exist", func() {
			JustBeforeEach(func() {
				cnerd.Delete(testLogger, containerID)
			})

			It("fails", func() {
				_, err := cnerd.GetProcess(testLogger, containerID, processID)
				Expect(err).To(MatchError(ContainSubstring("not found")))
			})
		})

		Context("when the process does not exist", func() {
			It("fails", func() {
				_, err := cnerd.GetProcess(testLogger, containerID, "not-existing-process-id")
				Expect(err).To(MatchError(ContainSubstring("process not-existing-process-id not found in container %s", containerID)))
			})
		})
	})

	Describe("GetTask", func() {
		JustBeforeEach(func() {
			spec = generateSpec(containerdContext, containerdClient, containerID)
			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())
		})

		AfterEach(func() {
			cnerd.Delete(testLogger, containerID)
		})

		It("gets a backing process object containing the task for a given container ID", func() {
			task, err := cnerd.GetTask(testLogger, containerID)
			Expect(err).NotTo(HaveOccurred())
			Expect(task.ID()).To(Equal(containerID))
		})

		It("returns an error when the container doesn't exist", func() {
			_, err := cnerd.GetTask(testLogger, "does-not-exist")
			Expect(err).To(MatchError(runcontainerd.ContainerNotFoundError{Handle: "does-not-exist"}))
		})
	})

	Describe("RemoveBundle", func() {
		JustBeforeEach(func() {
			spec = generateSpec(containerdContext, containerdClient, containerID)
			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())
			Expect(cnerd.Delete(testLogger, containerID)).To(Succeed())
		})

		It("deletes the containerd container by id", func() {
			Expect(cnerd.RemoveBundle(testLogger, containerID)).To(Succeed())

			containers := listContainers(testConfig.CtrBin, testConfig.Socket)
			Expect(containers).NotTo(ContainSubstring(containerID))
		})
	})

	Describe("Delete", func() {
		JustBeforeEach(func() {
			spec = generateSpec(containerdContext, containerdClient, containerID)
			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())
		})

		It("deletes the containerd task by container id", func() {
			Expect(cnerd.Delete(testLogger, containerID)).To(Succeed())

			tasks := listTasks(testConfig.CtrBin, testConfig.Socket)
			Expect(tasks).NotTo(ContainSubstring(containerID))
		})
	})

	Describe("State", func() {
		JustBeforeEach(func() {
			spec = generateSpec(containerdContext, containerdClient, containerID)
			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())
		})

		AfterEach(func() {
			cnerd.Delete(testLogger, containerID)
		})

		It("gets a nonzero pid and created status before Start", func() {
			pid, status, err := cnerd.State(testLogger, containerID)

			Expect(err).NotTo(HaveOccurred())
			Expect(pid).NotTo(BeZero())
			Expect(status).To(BeEquivalentTo(client.Created))
		})

		It("gets the pid and status of a running task", func() {
			Expect(cnerd.Start(testLogger, containerID)).To(Succeed())
			pid, status, err := cnerd.State(testLogger, containerID)

			Expect(err).NotTo(HaveOccurred())
			Expect(pid).NotTo(BeZero())
			Expect(status).To(BeEquivalentTo(client.Running))
		})
	})

	Describe("GetContainerPID", func() {
		JustBeforeEach(func() {
			spec = generateSpec(containerdContext, containerdClient, containerID)
			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())
			Expect(cnerd.Start(testLogger, containerID)).To(Succeed())
		})

		AfterEach(func() {
			cnerd.Delete(testLogger, containerID)
		})

		It("gets the container init process pid", func() {
			procls := listProcesses(testConfig.CtrBin, testConfig.Socket, containerID)
			containerPid, err := cnerd.GetContainerPID(testLogger, containerID)
			Expect(err).ToNot(HaveOccurred())
			Expect(procls).To(ContainSubstring(strconv.Itoa(int(containerPid))))
		})
	})

	Describe("OOMEvents", func() {
		var (
			processSpec *specs.Process
			events      <-chan *apievents.TaskOOM
		)

		JustBeforeEach(func() {
			spec = generateSpec(containerdContext, containerdClient, containerID, withLinuxResources(specs.LinuxResources{
				Memory: &specs.LinuxMemory{
					Limit: int64ptr(30 * 1024 * 1024),
					Swap:  int64ptr(30 * 1024 * 1024),
				},
			}))
			Expect(cnerd.Create(testLogger, containerID, spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())

			events = cnerd.OOMEvents(testLogger)
			Expect(cnerd.Start(testLogger, containerID)).To(Succeed())

			proc, err := cnerd.Exec(testLogger, containerID, processID, processSpec, processIO)
			Expect(err).NotTo(HaveOccurred())
			_, err = proc.Wait()
			Expect(err).NotTo(HaveOccurred())
		})

		AfterEach(func() {
			cnerd.Delete(testLogger, containerID)
		})

		Context("when OOM does not occur", func() {
			BeforeEach(func() {
				processSpec = &specs.Process{
					Args: []string{"/bin/echo", "hi"},
					Cwd:  "/",
				}
			})

			It("does not report OOM", func() {
				Consistently(events).ShouldNot(Receive())
			})
		})

		Context("when OOM occurs", func() {
			BeforeEach(func() {
				processSpec = &specs.Process{
					Args: []string{"/bin/usemem"},
					Cwd:  "/",
				}
			})

			It("reports OOM", func() {
				var event *apievents.TaskOOM
				Eventually(events, "10s").Should(Receive(&event), "<requesting dmesg>")
				Expect(event.ContainerID).To(Equal(containerID))
			})
		})
	})

	Context("when containerd is not running", func() {
		BeforeEach(func() {
			Expect(containerdProcess.Signal(syscall.SIGTERM)).To(Succeed())
			waitStatus, err := containerdProcess.Wait()
			Expect(err).NotTo(HaveOccurred())
			containerdProcess = nil
			Expect(waitStatus.ExitCode()).To(BeZero())
		})

		It("does not panic when loading the container metadata", func() {
			Expect(func() { cnerd.State(testLogger, "a-random-id") }).NotTo(Panic())
		})
	})

	Describe("BundleIDs", func() {
		AfterEach(func() {
			cnerd.Delete(testLogger, "banana")
			cnerd.Delete(testLogger, "banana2")
		})

		It("returns a filtered list of container handles", func() {
			spec = generateSpec(containerdContext, containerdClient, "banana")
			spec.Annotations = map[string]string{"hello": "potato", "abc": "boohoo"}
			Expect(cnerd.Create(testLogger, "banana", spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())
			spec = generateSpec(containerdContext, containerdClient, "banana2")
			spec.Annotations = map[string]string{"abc": "boohoo"}
			Expect(cnerd.Create(testLogger, "banana2", spec, maximusUID, maximusGID, initProcessIO)).To(Succeed())

			handles, err := cnerd.BundleIDs(
				runcontainerd.ContainerFilter{
					Label:        "hello",
					Value:        "potato",
					ComparisonOp: "==",
				}, runcontainerd.ContainerFilter{
					Label:        "abc",
					Value:        "boohoo",
					ComparisonOp: "==",
				})

			Expect(err).NotTo(HaveOccurred())
			Expect(handles).To(ConsistOf("banana"))
		})
	})
})

func createRootfs(modifyRootfs func(string), perm os.FileMode) string {
	var err error
	tmpDir, err := os.MkdirTemp("", "test-rootfs")
	Expect(err).NotTo(HaveOccurred())
	unpackedRootfs := filepath.Join(tmpDir, "unpacked")
	Expect(os.Mkdir(unpackedRootfs, perm)).To(Succeed())
	runCommand(exec.Command("tar", "xf", os.Getenv("GARDEN_TEST_ROOTFS"), "-C", unpackedRootfs))
	Expect(os.Chmod(tmpDir, perm)).To(Succeed())
	modifyRootfs(unpackedRootfs)
	return unpackedRootfs
}

func generateSpec(context context.Context, client *client.Client, containerID string, opts ...oci.SpecOpts) *specs.Spec {
	spec, err := oci.GenerateSpec(context, client, &containers.Container{ID: containerID}, opts...)
	Expect(err).NotTo(HaveOccurred())
	spec.Process.Args = []string{"/bin/sleep", "999999"}
	spec.Root = &specs.Root{
		Path: createRootfs(func(_ string) {}, 0755),
	}
	spec.Annotations = map[string]string{"container-type": "some-container-type"}

	return spec
}

func withLinuxResources(resources specs.LinuxResources) func(context.Context, oci.Client, *containers.Container, *oci.Spec) error {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, spec *oci.Spec) error {
		spec.Linux.Resources = &resources
		return nil
	}
}

func listContainers(ctr, socket string) string {
	return runCtr(ctr, socket, []string{"containers", "list"})
}

func listTasks(ctr, socket string) string {
	return runCtr(ctr, socket, []string{"tasks", "list"})
}

func listProcesses(ctr, socket, containerID string) string {
	return runCtr(ctr, socket, []string{"tasks", "ps", containerID})
}

func containerLabels(ctr, socket, handle string) map[string]interface{} {
	output := runCtr(ctr, socket, []string{"containers", "info", handle})

	var result map[string]interface{}
	Expect(json.Unmarshal([]byte(output), &result)).To(Succeed())
	return result["Labels"].(map[string]interface{})
}

func runCtr(ctr, socket string, args []string) string {
	defaultArgs := []string{"--address", socket, "--namespace", fmt.Sprintf("nerdspace%d", GinkgoParallelProcess())}
	cmd := exec.Command(ctr, append(defaultArgs, args...)...)

	session, err := gexec.Start(cmd, GinkgoWriter, GinkgoWriter)
	Expect(err).NotTo(HaveOccurred())
	Eventually(session, "10s").Should(gexec.Exit(0))

	return string(session.Out.Contents())
}

func randomInt(min, max int) int {
	return min + randomGenerator.Intn(max-min)
}

func randomString(len int) string {
	bytes := make([]byte, len)
	for i := 0; i < len; i++ {
		bytes[i] = byte(randomInt(65, 90))
	}
	return string(bytes)
}

func int64ptr(i int64) *int64 {
	return &i
}

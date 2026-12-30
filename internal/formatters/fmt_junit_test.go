package formatters_test

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cucumber/godog"
)

func Test_JUnitFormatter_StopOnFirstFailure(t *testing.T) {
	featureFile := "formatter-tests/features/stop_on_first_failure.feature"

	// First, verify the normal output (without StopOnFirstFailure)
	var normalBuf bytes.Buffer
	normalOpts := godog.Options{
		Format: "junit",
		Paths:  []string{featureFile},
		Output: &normalBuf,
		Strict: true,
	}

	normalSuite := godog.TestSuite{
		Name: "Normal Run",
		ScenarioInitializer: func(sc *godog.ScenarioContext) {
			setupStopOnFailureSteps(sc)
		},
		Options: &normalOpts,
	}
	if status := normalSuite.Run(); status != 1 {
		t.Fatalf("Expected suite to have status 1, but got %d", status)
	}

	// Parse the XML output
	var normalResult JunitPackageSuite
	err := xml.Unmarshal(normalBuf.Bytes(), &normalResult)
	if err != nil {
		t.Fatalf("Failed to parse XML output: %v", err)
	}

	// Now run with StopOnFirstFailure
	var stopBuf bytes.Buffer
	stopOpts := godog.Options{
		Format:        "junit",
		Paths:         []string{featureFile},
		Output:        &stopBuf,
		Strict:        true,
		StopOnFailure: true,
	}

	stopSuite := godog.TestSuite{
		Name: "Stop On First Failure",
		ScenarioInitializer: func(sc *godog.ScenarioContext) {
			setupStopOnFailureSteps(sc)
		},
		Options: &stopOpts,
	}
	if status := stopSuite.Run(); status != 1 {
		t.Fatalf("Expected suite to have status 1, but got %d", status)
	}

	// Parse the XML output
	var stopResult JunitPackageSuite
	err = xml.Unmarshal(stopBuf.Bytes(), &stopResult)
	if err != nil {
		t.Fatalf("Failed to parse XML output: %v", err)
	}

	for _, tt := range []struct {
		name         string
		result       JunitPackageSuite
		output       *bytes.Buffer
		secondStatus string
		skipped      int
	}{
		{"normal", normalResult, &normalBuf, "passed", 0},
		{"stop on failure", stopResult, &stopBuf, "skipped", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Log(tt.output.String())
			root := tt.result
			require.Len(t, root.TestSuites, 1)
			suite := root.TestSuites[0]
			require.Len(t, suite.TestCases, 2)

			// Skipped steps after a failure do not count as skipped test cases.
			first := suite.TestCases[0]
			assert.Equal(t, "failed", first.Status)
			assert.Equal(t, &JunitFailure{Message: "Step a failing step: step failed"}, first.Failure)
			assert.Empty(t, first.Error)
			assert.Equal(t, []JunitSkipped{{Message: "Step a passing step"}}, first.Skipped)

			second := suite.TestCases[1]
			assert.Equal(t, tt.secondStatus, second.Status)
			assert.Nil(t, second.Failure)
			assert.Empty(t, second.Error)
			assert.Empty(t, second.Skipped)

			assert.Equal(t, 2, suite.Tests)
			assert.Equal(t, 1, suite.Failures)
			assert.Zero(t, suite.Errors)
			assert.Equal(t, tt.skipped, suite.Skipped)
			assert.Equal(t, 2, root.Tests)
			assert.Equal(t, 1, root.Failures)
			assert.Zero(t, root.Errors)
			assert.Equal(t, tt.skipped, root.Skipped)
		})
	}
}

// setupStopOnFailureSteps registers the step definitions for the stop-on-failure test
func setupStopOnFailureSteps(sc *godog.ScenarioContext) {
	sc.Step(`^a passing step$`, func() error {
		return nil
	})
	sc.Step(`^a failing step$`, func() error {
		return fmt.Errorf("step failed")
	})
}

// JunitPackageSuite represents the JUnit XML structure for test suites
type JunitPackageSuite struct {
	XMLName    xml.Name          `xml:"testsuites"`
	Name       string            `xml:"name,attr"`
	Tests      int               `xml:"tests,attr"`
	Skipped    int               `xml:"skipped,attr"`
	Failures   int               `xml:"failures,attr"`
	Errors     int               `xml:"errors,attr"`
	Time       string            `xml:"time,attr"`
	TestSuites []*JunitTestSuite `xml:"testsuite"`
}

type JunitTestSuite struct {
	XMLName   xml.Name         `xml:"testsuite"`
	Name      string           `xml:"name,attr"`
	Tests     int              `xml:"tests,attr"`
	Skipped   int              `xml:"skipped,attr"`
	Failures  int              `xml:"failures,attr"`
	Errors    int              `xml:"errors,attr"`
	Time      string           `xml:"time,attr"`
	TestCases []*JunitTestCase `xml:"testcase"`
}

type JunitTestCase struct {
	XMLName xml.Name       `xml:"testcase"`
	Name    string         `xml:"name,attr"`
	Status  string         `xml:"status,attr"`
	Time    string         `xml:"time,attr"`
	Failure *JunitFailure  `xml:"failure,omitempty"`
	Error   []*JunitError  `xml:"error,omitempty"`
	Skipped []JunitSkipped `xml:"skipped"`
}

type JunitFailure struct {
	Message string `xml:"message,attr"`
	Type    string `xml:"type,attr,omitempty"`
}

type JunitError struct {
	XMLName xml.Name `xml:"error,omitempty"`
	Message string   `xml:"message,attr"`
	Type    string   `xml:"type,attr"`
}

type JunitSkipped struct {
	Message string  `xml:"message,attr"`
	Type    *string `xml:"type,attr"`
}

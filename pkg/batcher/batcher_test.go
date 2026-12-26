// Copyright 2024 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the 'License');
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//    http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an 'AS IS' BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package batcher

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const (
	defaultMaxDelay = 50 * time.Millisecond
	slowMaxDelay    = 5 * defaultMaxDelay
)

func mockExecution(inputs []string) (map[string]string, error) {
	results := make(map[string]string)
	for _, input := range inputs {
		results[input] = input
	}
	return results, nil
}

func mockExecutionWithError(inputs []string) (map[string]string, error) {
	results := make(map[string]string)
	for _, input := range inputs {
		results[input] = input
	}
	return results, errors.New("mock execution error")
}

func TestBatcher(t *testing.T) {
	t.Parallel()
	type testCase struct {
		name         string
		mockFunc     func(inputs []string) (map[string]string, error)
		maxEntries   int
		maxDelay     time.Duration
		tasks        []string
		expectErrors bool
		expectResult bool
	}

	tests := []testCase{
		{
			name:         "TestBatcher: single task",
			mockFunc:     mockExecution,
			maxEntries:   10,
			maxDelay:     defaultMaxDelay,
			tasks:        []string{"task1"},
			expectResult: true,
			expectErrors: false,
		},
		{
			name:         "TestBatcher: multiple tasks",
			mockFunc:     mockExecution,
			maxEntries:   10,
			maxDelay:     defaultMaxDelay,
			tasks:        []string{"task1", "task2", "task3"},
			expectResult: true,
			expectErrors: false,
		},
		{
			name:         "TestBatcher: same task",
			mockFunc:     mockExecution,
			maxEntries:   10,
			maxDelay:     defaultMaxDelay,
			tasks:        []string{"task1", "task1", "task1"},
			expectResult: true,
			expectErrors: false,
		},
		{
			name:         "TestBatcher: max capacity",
			mockFunc:     mockExecution,
			maxEntries:   5,
			maxDelay:     slowMaxDelay,
			tasks:        []string{"task1", "task2", "task3", "task4", "task5"},
			expectResult: true,
			expectErrors: false,
		},
		{
			name:         "TestBatcher: max delay",
			mockFunc:     mockExecution,
			maxEntries:   100,
			maxDelay:     defaultMaxDelay,
			tasks:        []string{"task1", "task2", "task3", "task4"},
			expectResult: true,
			expectErrors: false,
		},
		{
			name:         "TestBatcher: no execution without max delay or max entries",
			mockFunc:     mockExecution,
			maxEntries:   10,
			maxDelay:     slowMaxDelay,
			tasks:        []string{"task1", "task2", "task3"},
			expectResult: false,
		},
		{
			name:         "TestBatcher: error handling",
			mockFunc:     mockExecutionWithError,
			maxEntries:   10,
			maxDelay:     defaultMaxDelay,
			tasks:        []string{"errorTask"},
			expectErrors: true,
		},
		{
			name:         "TestBatcher: immediate execution",
			mockFunc:     mockExecution,
			maxEntries:   10,
			maxDelay:     0,
			tasks:        []string{"task1"},
			expectResult: true,
			expectErrors: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			b := New(tc.maxEntries, tc.maxDelay, tc.mockFunc)
			resultChans := make([]chan BatchResult[string], len(tc.tasks))

			var wg sync.WaitGroup

			for i := range tc.tasks {
				wg.Add(1)
				go func(taskNum int) {
					defer wg.Done()
					task := fmt.Sprintf("task%d", taskNum)
					resultChans[taskNum] = make(chan BatchResult[string], 1)
					b.AddTask(task, resultChans[taskNum])
				}(i)
			}

			wg.Wait()

			for i := range tc.tasks {
				select {
				case r := <-resultChans[i]:
					task := fmt.Sprintf("task%d", i)
					if tc.expectErrors && r.Err == nil {
						t.Errorf("Expected error for task %v, but got %v", task, r.Err)
					}
					if r.Result != task && tc.expectResult {
						t.Errorf("Expected result for task %v, but got %v", task, r.Result)
					}
				case <-time.After(slowMaxDelay - defaultMaxDelay):
					if tc.expectResult {
						t.Errorf("Timed out waiting for result of task %d", i)
					}
				}
			}
		})
	}
}

func TestDuplicateTaskKeepsBatchDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const delay = 500 * time.Millisecond
		b := New(10, delay, mockExecution)
		defer close(b.taskChan)

		first := make(chan BatchResult[string], 1)
		second := make(chan BatchResult[string], 1)
		start := time.Now()
		b.AddTask("node", first)
		time.Sleep(delay / 2)
		b.AddTask("node", second)

		for _, ch := range []chan BatchResult[string]{first, second} {
			if got := <-ch; got.Err != nil || got.Result != "node" {
				t.Fatalf("unexpected result: %+v", got)
			}
		}
		if elapsed := time.Since(start); elapsed != delay {
			t.Fatalf("batch completed after %v, want %v", elapsed, delay)
		}
	})
}

func TestBatcherConcurrentTaskAdditions(t *testing.T) {
	numTasks := 100
	var wg sync.WaitGroup

	b := New(numTasks, 1*time.Second, mockExecution)
	resultChans := make([]chan BatchResult[string], numTasks)

	for i := range numTasks {
		wg.Add(1)
		go func(taskNum int) {
			defer wg.Done()
			task := fmt.Sprintf("task%d", taskNum)
			resultChans[taskNum] = make(chan BatchResult[string], 1)
			b.AddTask(task, resultChans[taskNum])
		}(i)
	}

	wg.Wait()

	for i := range numTasks {
		r := <-resultChans[i]
		task := fmt.Sprintf("task%d", i)
		if r.Err != nil {
			t.Errorf("Expected no error for task %v, but got %v", task, r.Err)
		}
		if r.Result != task {
			t.Errorf("Expected result %v for task %v, but got %v", task, task, r.Result)
		}
	}
}

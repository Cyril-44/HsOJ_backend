package iplocation

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func writeXDBFixture(t *testing.T, path string, ipv6 bool, startIP []byte, region string) {
	t.Helper()
	const headerSize = 256
	const vectorIndexSize = 256 * 256 * 8
	dataOffset := headerSize + vectorIndexSize
	data := []byte(region)
	indexOffset := dataOffset + len(data)
	ipSize := len(startIP)
	segmentSize := ipSize*2 + 2 + 4
	index := make([]byte, segmentSize)
	if ipv6 {
		copy(index, startIP)
		copy(index[ipSize:], startIP)
	} else {
		for i := range startIP {
			index[i] = startIP[len(startIP)-1-i]
			index[ipSize+i] = startIP[len(startIP)-1-i]
		}
	}
	binary.LittleEndian.PutUint16(index[ipSize*2:], uint16(len(data)))
	binary.LittleEndian.PutUint32(index[ipSize*2+2:], uint32(dataOffset))

	file := make([]byte, indexOffset+len(index))
	binary.LittleEndian.PutUint16(file[0:], 3) // XDB structure 3.0
	binary.LittleEndian.PutUint16(file[2:], 1) // vector index
	binary.LittleEndian.PutUint32(file[8:], uint32(indexOffset))
	binary.LittleEndian.PutUint32(file[12:], uint32(indexOffset+len(index)-1))
	ipVersion := uint16(4)
	if ipv6 {
		ipVersion = 6
	}
	binary.LittleEndian.PutUint16(file[16:], ipVersion)
	binary.LittleEndian.PutUint16(file[18:], 4)
	copy(file[dataOffset:], data)
	copy(file[indexOffset:], index)
	vectorOffset := headerSize + int(startIP[0])*256*8 + int(startIP[1])*8
	binary.LittleEndian.PutUint32(file[vectorOffset:], uint32(indexOffset))
	binary.LittleEndian.PutUint32(file[vectorOffset+4:], uint32(indexOffset+len(index)-1))
	if err := os.WriteFile(path, file, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestGeneratedOfflineDatabasesResolveWithoutPersistingIP(t *testing.T) {
	dir := t.TempDir()
	v4Path := filepath.Join(dir, "v4.xdb")
	v6Path := filepath.Join(dir, "v6.xdb")
	writeXDBFixture(t, v4Path, false, []byte{8, 8, 8, 8}, "United States|California|San Francisco|Fixture ISP|US")
	writeXDBFixture(t, v6Path, true, []byte{0x24, 0x0e, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14},
		"中国|广东省|深圳|Fixture Telecom|CN")

	resolver, err := NewResolver(v4Path, v6Path)
	if err != nil {
		t.Fatal(err)
	}
	defer resolver.Close()
	foreign := resolver.Locate("8.8.8.8")
	if foreign == nil || *foreign != (Location{Kind: "location", Country: "United States", CountryCode: "US", Region: "California", City: "San Francisco", ISP: "Fixture ISP"}) {
		t.Fatalf("foreign location = %+v", foreign)
	}
	china := resolver.Locate("240e:0102:0304:0506:0708:090a:0b0c:0d0e")
	if china == nil || *china != (Location{Kind: "location", Country: "中国", CountryCode: "CN", Region: "广东省", City: "深圳", ISP: "Fixture Telecom"}) {
		t.Fatalf("China location = %+v", china)
	}
	for _, raw := range []string{"127.0.0.1", "::1", "10.1.2.3", "fd00::1", "169.254.1.2", "fe80::1", "0.0.0.0", "::"} {
		if location := resolver.Locate(raw); location == nil || location.Kind != "private" {
			t.Fatalf("%s location = %+v, want private", raw, location)
		}
	}

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if location := resolver.Locate("8.8.8.8"); location == nil || location.Country != "United States" {
					errs <- errors.New("concurrent lookup failed")
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for failure := range errs {
		t.Error(failure)
	}
}

type fixtureSearcher struct {
	mu     sync.Mutex
	region string
	closed bool
}

func (s *fixtureSearcher) Search(any) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", errors.New("searcher closed")
	}
	return s.region, nil
}

func (s *fixtureSearcher) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
}

func TestLocationClassificationAndFormatting(t *testing.T) {
	empty := &Resolver{}
	if location := empty.Locate("203.0.113.10"); location == nil || location.Kind != "unknown" {
		t.Fatalf("missing database location = %+v", empty.Locate("203.0.113.10"))
	}
	if location := empty.Locate("not-an-ip"); location == nil || location.Kind != "unknown" {
		t.Fatalf("malformed location = %+v", empty.Locate("not-an-ip"))
	}
	if location := empty.Locate(""); location != nil {
		t.Fatalf("absent location = %+v", location)
	}

	searcher := &fixtureSearcher{region: "unknown|0|  |unknown|0"}
	resolver := &Resolver{searchers: []regionSearcher{searcher}}
	if location := resolver.Locate("203.0.113.10"); location == nil || location.Kind != "unknown" {
		t.Fatalf("placeholder location = %+v", location)
	}
	resolver.Close()
	if !searcher.closed {
		t.Fatal("resolver close did not close searcher")
	}
}

func TestInvalidConfiguredDatabaseFailsStartup(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.xdb")
	if _, err := NewResolver(missing, ""); err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("missing database error = %v", err)
	}
	invalid := filepath.Join(t.TempDir(), "invalid.xdb")
	if err := os.WriteFile(invalid, []byte("not an xdb"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewResolver("", invalid); err == nil || !strings.Contains(err.Error(), invalid) {
		t.Fatalf("invalid database error = %v", err)
	}
}

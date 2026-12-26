// Package contracts tests the interfaces between workflows, their callers and the code that reads their output.
//
// The tests read the workflow declarations of this checkout and call the selection and validation code that a hosted
// run calls. They need neither credentials nor network access. Run them with
//
//	go test ./contracts
//
// testdata/REPOSITORY-REVISION holds public files of a consumer. To refresh one, copy the file from the new revision,
// rename the directory and adapt the expectations:
//
//	git -C ../platform show REVISION:product.toml > contracts/testdata/platform-REVISION/product.toml
package contracts

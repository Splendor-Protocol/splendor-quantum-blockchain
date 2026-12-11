package main

// labAuthorityEnv names the lab amendment profile file. Only a binary built
// with -tags authoritylab reads it; any other binary refuses to start when it
// is set.
const labAuthorityEnv = "SQC_AUTHORITY_LAB_FILE"

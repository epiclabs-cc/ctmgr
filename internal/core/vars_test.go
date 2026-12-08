package core

import "testing"

func TestIsTagVarAcceptsConventionNames(t *testing.T) {
	for _, name := range []string{
		"IMG_TAG",       // the bare convention var (the v0.1.x compat form)
		"IMG_TAG_DB",    // suffixed
		"IMG_TAG_WEB",   // suffixed
		"IMG_TAG_T2",    // digits in the suffix
		"IMG_TAG_A_B_C", // underscores inside the suffix
		"IMG_TAG_X9_",   // a trailing underscore is still charset-legal
	} {
		if !IsTagVar(name) {
			t.Errorf("IsTagVar(%q) = false, want true", name)
		}
	}
}

func TestIsTagVarRejectsEverythingElse(t *testing.T) {
	for _, name := range []string{
		"",                // empty
		"DB_TAG",          // the D3-era example: prefix not IMG_TAG
		"REDIS_TAG",       // ditto
		"IMG_NAME_DB",     // an image NAME: never a tag var
		"IMG_NAME_WEB",    // ditto
		"IMG_TAGS",        // prefix almost-miss
		"img_tag",         // case-sensitive prefix
		"Img_Tag_DB",      // ditto
		"IMG_TAG_DB ",     // no trimming: caller passes exact names
		"_IMG_TAG",        // leading underscore
		"IMG_TAG-DB",      // dash is not a var-name char
		"IMG_TAG DB",      // space
		"IMG_TAG;rm -rf/", // hostile
		"PORT",            // an unrelated setting
	} {
		if IsTagVar(name) {
			t.Errorf("IsTagVar(%q) = true, want false", name)
		}
	}
}

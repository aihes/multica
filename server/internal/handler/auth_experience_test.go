package handler

import "testing"

func TestExperienceVerificationCodeRequiresExactAllowlistedEmail(t *testing.T) {
	t.Setenv(experienceVerificationCodeEnv, "000000")
	t.Setenv(experienceEmailsEnv, " demo@example.com,second@example.com ")

	if !isExperienceVerificationEnabledForEmail("DEMO@example.com") {
		t.Fatal("expected normalized allowlisted email to be enabled")
	}
	if !isExperienceVerificationCode("demo@example.com", "000000") {
		t.Fatal("expected configured code to match allowlisted email")
	}
	if isExperienceVerificationCode("other@example.com", "000000") {
		t.Fatal("experience code must not work for a non-allowlisted email")
	}
	if isExperienceVerificationCode("demo@example.com", "000001") {
		t.Fatal("wrong experience code must be rejected")
	}
}

func TestExperienceVerificationCodeRejectsInvalidConfiguration(t *testing.T) {
	t.Setenv(experienceVerificationCodeEnv, "12345")
	t.Setenv(experienceEmailsEnv, "demo@example.com")

	if isExperienceVerificationEnabledForEmail("demo@example.com") {
		t.Fatal("non-six-digit code must disable the experience shortcut")
	}
	if isExperienceVerificationCode("demo@example.com", "12345") {
		t.Fatal("invalid experience code must not be accepted")
	}
}

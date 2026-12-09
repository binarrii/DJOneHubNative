package main

import (
	"strings"
	"time"

	"github.com/iniwex5/vohive/internal/modem"
)

const (
	msisdnSourceSIM        = "sim"
	msisdnSourceLocalNote  = "local_note"
	msisdnSourceModuleNote = "module_note"
	msisdnRetryCooldown    = 15 * time.Second
)

type simMSISDNCache struct {
	simKey       string
	simNumber    string
	simProbed    bool
	simCheckedAt time.Time

	moduleNotes     map[string]string
	moduleLoaded    bool
	moduleCheckedAt time.Time
}

func (a *app) invalidateSIMMSISDNCache() {
	if a == nil {
		return
	}
	a.msisdnMu.Lock()
	a.msisdnCache.simKey = ""
	a.msisdnCache.simNumber = ""
	a.msisdnCache.simProbed = false
	a.msisdnCache.simCheckedAt = time.Time{}
	a.msisdnMu.Unlock()
}

func (a *app) invalidateAllMSISDNCache() {
	if a == nil {
		return
	}
	a.msisdnMu.Lock()
	a.msisdnCache = simMSISDNCache{}
	a.msisdnMu.Unlock()
}

func (a *app) syncCachedModuleNotes(notes map[string]moduleProfileNote) {
	if a == nil {
		return
	}
	mapped := make(map[string]string, len(notes)*2)
	for key, note := range notes {
		phone := strings.TrimSpace(note.Phone)
		if phone == "" {
			continue
		}
		trimmedKey := strings.TrimSpace(key)
		if trimmedKey != "" {
			mapped[trimmedKey] = phone
		}
		if normalized := normalizeSIMIdentifier(key); normalized != "" {
			mapped[normalized] = phone
		}
	}
	a.msisdnMu.Lock()
	a.msisdnCache.moduleNotes = mapped
	a.msisdnCache.moduleLoaded = true
	a.msisdnCache.moduleCheckedAt = time.Now()
	a.msisdnMu.Unlock()
}

func (a *app) updateCachedModuleNotePhone(iccid, phone string) {
	if a == nil {
		return
	}
	trimmedICCID := strings.TrimSpace(iccid)
	normalizedICCID := normalizeSIMIdentifier(iccid)
	trimmedPhone := strings.TrimSpace(phone)

	a.msisdnMu.Lock()
	defer a.msisdnMu.Unlock()
	if a.msisdnCache.moduleNotes == nil {
		a.msisdnCache.moduleNotes = make(map[string]string)
	}
	if trimmedPhone == "" {
		if trimmedICCID != "" {
			delete(a.msisdnCache.moduleNotes, trimmedICCID)
		}
		if normalizedICCID != "" {
			delete(a.msisdnCache.moduleNotes, normalizedICCID)
		}
		return
	}
	if trimmedICCID != "" {
		a.msisdnCache.moduleNotes[trimmedICCID] = trimmedPhone
	}
	if normalizedICCID != "" {
		a.msisdnCache.moduleNotes[normalizedICCID] = trimmedPhone
	}
}

func lookupCachedModuleNotePhone(notes map[string]string, iccid string) string {
	if len(notes) == 0 {
		return ""
	}
	trimmed := strings.TrimSpace(iccid)
	if trimmed != "" {
		if phone := strings.TrimSpace(notes[trimmed]); phone != "" {
			return phone
		}
	}
	if normalized := normalizeSIMIdentifier(trimmed); normalized != "" {
		if phone := strings.TrimSpace(notes[normalized]); phone != "" {
			return phone
		}
	}
	return ""
}

func (a *app) isBusyForBackgroundPhonebookProbe() bool {
	if isActiveESIMOperation(a.currentESIMOperation()) {
		return true
	}
	if a.activeCallSession() != nil {
		return true
	}
	a.callMu.Lock()
	incoming := a.callURCIncoming && time.Since(a.callURCAt) < 30*time.Second
	a.callMu.Unlock()
	return incoming
}

func (a *app) localProfileNotePhone(iccid string) string {
	trimmed := strings.TrimSpace(iccid)
	if trimmed == "" {
		return ""
	}
	a.profileNotesMu.Lock()
	defer a.profileNotesMu.Unlock()
	if err := a.loadProfileNotesLocked(); err != nil {
		return ""
	}
	if note, ok := a.profileNotes[trimmed]; ok {
		if phone := strings.TrimSpace(note.Phone); phone != "" {
			return phone
		}
	}
	normalized := normalizeSIMIdentifier(trimmed)
	if normalized == "" {
		return ""
	}
	for key, note := range a.profileNotes {
		if normalizeSIMIdentifier(key) == normalized {
			if phone := strings.TrimSpace(note.Phone); phone != "" {
				return phone
			}
		}
	}
	return ""
}

// enrichStatusMSISDN 按优先级解析当前 SIM 卡的本机号码并填充 MSISDN / MSISDNSource：
// 1. SIM 卡内原生记录（AT+CNUM -> AT+CRSM EF_MSISDN 0x6F40，按 ICCID|IMSI 缓存）；
// 2. 本机按 ICCID 保存的号码资料（profile-notes.json，内存热读取）；
// 3. 模块 ME 资料库中按 ICCID 保存的号码资料（单次探测并缓存，通话或 eSIM 操作期间跳过）。
func (a *app) enrichStatusMSISDN(status *modem.DeviceStatus) {
	if a == nil || status == nil {
		return
	}
	iccid := strings.TrimSpace(status.ICCID)
	imsi := strings.TrimSpace(status.IMSI)
	if !status.SimInserted || (iccid == "" && imsi == "") {
		a.invalidateSIMMSISDNCache()
		status.MSISDN = ""
		status.MSISDNSource = ""
		return
	}

	// 一级：优先使用已有的 SIM 卡内号码（如串口 modem.Manager 已采集）
	if existing := strings.TrimSpace(status.MSISDN); existing != "" {
		status.MSISDN = existing
		status.MSISDNSource = msisdnSourceSIM
		return
	}

	simKey := normalizeSIMIdentifier(iccid) + "|" + imsi
	a.msisdnMu.Lock()
	if a.msisdnCache.simKey != simKey {
		a.msisdnCache.simKey = simKey
		a.msisdnCache.simNumber = ""
		a.msisdnCache.simProbed = false
		a.msisdnCache.simCheckedAt = time.Time{}
	}
	cachedSIMNumber := a.msisdnCache.simNumber
	shouldProbeSIM := !a.msisdnCache.simProbed &&
		(a.msisdnCache.simCheckedAt.IsZero() || time.Since(a.msisdnCache.simCheckedAt) >= msisdnRetryCooldown)
	a.msisdnMu.Unlock()

	if cachedSIMNumber != "" {
		status.MSISDN = cachedSIMNumber
		status.MSISDNSource = msisdnSourceSIM
		return
	}

	if shouldProbeSIM && !isActiveESIMOperation(a.currentESIMOperation()) {
		num, complete := modem.QueryMSISDNByAT(a.runATCommand)
		a.msisdnMu.Lock()
		if a.msisdnCache.simKey == simKey {
			a.msisdnCache.simNumber = num
			a.msisdnCache.simProbed = complete
			a.msisdnCache.simCheckedAt = time.Now()
		}
		a.msisdnMu.Unlock()
		if num != "" {
			status.MSISDN = num
			status.MSISDNSource = msisdnSourceSIM
			return
		}
	}

	// 二级：本机按 ICCID 保存的号码备注
	if iccid != "" {
		if phone := a.localProfileNotePhone(iccid); phone != "" {
			status.MSISDN = phone
			status.MSISDNSource = msisdnSourceLocalNote
			return
		}
	}

	// 三级：模块 ME 资料库备注
	if iccid != "" {
		a.msisdnMu.Lock()
		moduleLoaded := a.msisdnCache.moduleLoaded
		cachedModulePhone := lookupCachedModuleNotePhone(a.msisdnCache.moduleNotes, iccid)
		shouldProbeModule := !moduleLoaded &&
			(a.msisdnCache.moduleCheckedAt.IsZero() || time.Since(a.msisdnCache.moduleCheckedAt) >= msisdnRetryCooldown)
		a.msisdnMu.Unlock()

		if moduleLoaded {
			if cachedModulePhone != "" {
				status.MSISDN = cachedModulePhone
				status.MSISDNSource = msisdnSourceModuleNote
				return
			}
			status.MSISDN = ""
			status.MSISDNSource = ""
			return
		}

		if shouldProbeModule && !a.isBusyForBackgroundPhonebookProbe() {
			a.moduleNotesMu.Lock()
			notes, _, _, _, err := a.readModuleESIMNotes()
			a.moduleNotesMu.Unlock()
			if err == nil {
				a.syncCachedModuleNotes(notes)
				a.msisdnMu.Lock()
				phone := lookupCachedModuleNotePhone(a.msisdnCache.moduleNotes, iccid)
				a.msisdnMu.Unlock()
				if phone != "" {
					status.MSISDN = phone
					status.MSISDNSource = msisdnSourceModuleNote
					return
				}
			} else {
				a.msisdnMu.Lock()
				a.msisdnCache.moduleCheckedAt = time.Now()
				a.msisdnMu.Unlock()
			}
		}
	}

	status.MSISDN = ""
	status.MSISDNSource = ""
}

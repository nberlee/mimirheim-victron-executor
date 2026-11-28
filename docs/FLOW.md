# Flow: what is done when

Three loops run at different rhythms: the executor's evaluation cycle, the
write burst inside one cycle, and the Victron controller that runs on its own
once the schedule is handed over. The code lives in
`internal/service/service.go` (cycle), `internal/scheduler/scheduler.go`
(conversion) and `internal/victron/apply.go` (write burst).


## 1. One evaluation cycle

```mermaid
flowchart TD
    T1([startup, after retained\nmessages settle]) --> EV
    T2([MQTT message on a\nwatched topic]) --> EV
    T3([ticker: every\nreevaluate_interval]) --> EV

    EV[evaluate] --> OV{override_disabled?}
    OV -- yes --> OVX[write nothing,\nreport status]
    OV -- no --> WIF{write-in-flight marker\nleft by a dead process?}
    WIF -- yes --> WIFX[Mode = 0,\nclear marker]
    WIF -- no --> G1

    subgraph GATES [gates: any failure goes to handleUnusable]
        direction TB
        G1["buildSchedule\nparse retained payload,\nrequire solve_time_utc or per-step ts"]
        G2["policy.Validate\nsolve_status, age < stale_after, not in future,\nmonotonic steps, horizon length, kW limits,\ngrid charge / export allowed"]
        G3["not the same solve that already\nfailed half-written"]
        G4["startSoc\nread /Dc/Battery/Soc,\nfallback: optimiser soc_kwh"]
        G5["scheduler.Build\nkW plan to target-SOC slots (diagram 2)"]
        G6["state file: set write-in-flight\nmarker and solve id"]
        G1 --> G2 --> G3 --> G4 --> G5 --> G6
    end

    GATES -. any gate fails .-> UN
    G6 --> APPLY

    APPLY["victron.Apply\nwrite burst (diagram 3)"] --> APPLYok{ok?}
    APPLYok -- no --> WF["handleWriteFailure\nMode = 0 now,\nremember solve as partial"]
    APPLYok -- yes --> SAVE["state file: last solve,\nlast write, clear markers"]
    SAVE --> SAVEok{saved?}
    SAVEok -- no --> UNDO[undo: Mode = 0]
    SAVEok -- yes --> DONE[status endpoint +\none audit log line]

    UN[handleUnusable] --> AGE{plan already on the GX\nyounger than stale_after?}
    AGE -- yes --> KEEP["leave it running,\nstatus: waiting for fresh schedule"]
    AGE -- no --> FB{fallback_on_invalid}
    FB -- disable --> OFF[Mode = 0]
    FB -- leave_mode --> NOOP[nothing written]
```

## 2. scheduler.Build: kW plan to target-SOC windows

```mermaid
flowchart TD
    IN[parsed schedule +\nmeasured start SOC] --> DROP[drop steps already over,\nkeep the one containing now]
    DROP --> LOOP

    subgraph LOOP [project: per step]
        direction TD
        CLS[classify by battery kW\nand deadband] --> INT{intent}
        INT -- charge --> SD["soc_end = soc + kW * h * eff_charge / capacity"]
        INT -- discharge_house\nor export --> SD2["soc_end = soc - kW * h / eff_discharge / capacity"]
        INT -- idle --> HOLD[soc_end = soc,\nor optimiser's predicted SOC\nif within reanchor limit]
        SD --> CL
        SD2 --> CL
        HOLD --> CL
        CL{soc_end within\nmin..max + tolerance?} -- no, clamp_soc off --> ERR[reject schedule]
        CL -- no, clamp_soc on --> CLAMP[clamp, warn]
        CL -- yes --> WIN
        CLAMP --> WIN
        WIN[window\nStrategy, Restrictions,\nAllowGridFeedIn]
    end

    LOOP --> PACK[pack: merge neighbours with\nidentical window and equal power,\nkeep arrivals apart from holds,\ncap at 48 slots]
    PACK --> VS[ValidateSlot on every slot]
    VS --> OUT[Plan: slots + warnings]
```

How `window` sets the three per-slot bits:

```mermaid
flowchart LR
    P1[policy.allow_grid_charge = false] --> R1["Restrictions |= GRID2BAT"]
    P2[policy.allow_battery_export = false] --> R2["Restrictions |= BAT2GRID"]
    I1[intent = export,\nexport allowed] --> R3["Restrictions &= ~BAT2GRID\nAllowGridFeedIn = true"]
    G1[step exports to grid, or\ndefault_allow_grid_feed_in] --> F1[AllowGridFeedIn = true]
    I2[unflagged step, intent = idle,\nidle_strategy = selfconsume,\nno predicted SOC in step] --> S1[Strategy = SELFCONSUME]
    Z1[zero_exchange_active = true,\nmax_soc = 100,\nESS floor known and >= min_soc - tol,\nnot a care hold or top hold,\nstill in range after saturation] --> S3["Strategy = SELFCONSUME\nAllowGridFeedIn = default\npolicy restrictions"]
    Z2[flagged step that fails\nany of those] --> S2
    ELSE[everything else] --> S2[Strategy = TARGETSOC]
```

## 3. victron.Apply: the write burst

```mermaid
flowchart TD
    A0[validate every slot and\nsystem parameter locally] --> A1["read /Settings/DynamicEss/Mode"]
    A1 --> VRM{VRM mode 1, 2 or 3?}
    VRM -- yes, take_over off --> REFUSE[refuse, nothing written]
    VRM -- yes, take_over on --> Q
    VRM -- no --> A2
    A1 -- unreadable --> REFUSE
    A2[read all managed settings\nin one group GetValue] --> Q{quiesce_mode\nor taking over VRM?}
    Q -- yes --> QOFF[Mode = 0]
    Q -- no --> SYS
    QOFF --> SYS
    SYS[BatteryCapacity,\nSystemEfficiency,\nBatteryChargeLimit,\nBatteryDischargeLimit,\nGridImportLimit,\nGridExportLimit] --> SLOTS

    subgraph SLOTS [for slot 0..47]
        direction TD
        CH{slot unchanged?} -- yes --> SKIP[skip]
        CH -- no --> DEACT[Duration = 0]
        DEACT --> USED{slot in plan?}
        USED -- yes --> W["Start, TargetSoc, Soc,\nAllowGridFeedIn, Restrictions,\nStrategy, Flags,\nToEVBattery = empty object if registered"]
        W --> ACT[Duration = N]
        USED -- no --> CLR[all fields = 0]
    end

    SLOTS --> VER[read back and verify\nevery written value]
    VER -- mismatch --> FAIL[error: partial write]
    VER -- ok --> MODE{set_mode_when_valid?}
    MODE -- yes --> M4[Mode = 4 if not already,\nread back]
    MODE -- no, was quiesced --> M4b[restore Mode = 4]
    MODE -- no --> END
    M4 --> END[done: hub4control /\nvenus-dynamicess owns execution]
    M4b --> END
```

## 4. After the hand-over: the Victron controller

```mermaid
flowchart TD
    TICK([every few seconds]) --> FIND["active slot: Start <= now < Start + Duration"]
    FIND -- none --> IDLE[controller default behaviour]
    FIND -- found --> RATE["rate = (TargetSoc - measured SOC)\n* capacity / time left in window"]
    RATE --> CAP[cap by BatteryChargeLimit,\nBatteryDischargeLimit,\nRestrictions bits,\nActiveSocLimit]
    CAP --> STRAT{Strategy}
    STRAT -- TARGETSOC --> S0["surplus -> grid\nshortfall <- grid"]
    STRAT -- SELFCONSUME --> S1["surplus -> battery\nshortfall <- battery"]
    STRAT -- PROBATTERY --> S2["surplus -> battery\nshortfall <- grid"]
    STRAT -- PROGRID --> S3["surplus -> grid\nshortfall <- battery"]
    S0 --> FEED
    S1 --> FEED
    S2 --> FEED
    S3 --> FEED
    FEED["AllowGridFeedIn ->\nhub4 /Overrides/FeedInExcess"] --> SET[ESS grid setpoint,\nMaxChargePower,\nMaxDischargePower]
```

## Timing notes

- The whole conversion re-runs from the measured SOC every cycle. Drift between plan and battery is corrected by rewriting targets, not left to the controller.
- Unchanged slots are skipped, so a quiet cycle is a group read, a compare and no writes.
- `stale_after` is measured from the solve time inside the payload, never from receipt time, so a replayed retained message cannot revive an expired plan.
- The state file is written before the D-Bus writes. A crash in between leaves a marker that makes the next process switch Dynamic ESS off before it writes anything new.

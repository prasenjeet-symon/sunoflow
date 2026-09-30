using System;
using System.Drawing;
using System.IO;
using System.Media;
using System.Reflection;
using System.Threading;
using System.Threading.Tasks;
using System.Windows.Forms;

namespace SunoFlow;

/// <summary>
/// The tray application. Owns the <c>NotifyIcon</c> + context menu, the global
/// hotkey, the recording state machine, and the transcription flow. This is the
/// Windows counterpart of the macOS <c>AppDelegate</c> — same state machine
/// (<c>sidecarOffline → idle → recording → processing → idle</c>), same soft-
/// fail behaviour, same paste-then-learn flow.
/// </summary>
internal sealed class TrayApp : IDisposable
{
    private enum State { SidecarOffline, Idle, Recording, Processing }

    private readonly NotifyIcon _tray = new();
    private readonly HotkeyManager _hotkey = new();

    /// <summary>Second system-wide hotkey: cycles the writing voice. Separate
    /// manager because each owns its own registration and message sink.</summary>
    private readonly HotkeyManager _toneHotkey = new();
    private readonly ToolStripMenuItem _toneItem = new("Tone");
    private AudioRecorder _recorder = new(Preferences.Instance.MicDeviceId);
    private readonly DictationOverlay _overlay = new();
    private readonly EditLearner _editLearner = new();

    /// <summary>Offers the transcript when a dictation had nowhere to go. Built
    /// lazily on first use — most dictations never need it.</summary>
    private TranscriptCard? _card;
    private readonly SidecarSupervisor _sidecar = new();
    private readonly System.Windows.Forms.Timer _healthTimer = new();
    private System.Windows.Forms.Timer? _maxRecTimer;

    /// <summary>Screen OCR for the dictation currently being recorded, started
    /// the moment recording began. See <see cref="StartScreenCapture"/>. Null
    /// when this dictation is not collecting screen context.</summary>
    private Task<ScreenContext.ScreenCapture>? _screenCapture;

    /// <summary>The foreground application as it was when recording began. Read
    /// there rather than at stop so it is the app the user was actually dictating
    /// into, matching the macOS client. See <see cref="ForegroundApp"/>.</summary>
    private ForegroundApp.Snapshot _appContext = ForegroundApp.Snapshot.Empty;

    // Captured on the UI thread at construction so async continuations can
    // marshal back to it (TrayApp is not a Control and has no BeginInvoke).
    private readonly SynchronizationContext _ui;

    private State _state = State.SidecarOffline;
    private string? _lastTranscript;

    // Read from /health every poll. The engine being up says nothing about
    // whether it can produce words: with no model downloaded it answers every
    // clip with an empty transcript.
    private bool _modelLoaded;

    /// <summary>Why the model would not start, or null. "Present but broken" and
    /// "never downloaded" both leave <see cref="_modelLoaded"/> false, and the
    /// tray used to tell both of them to download a model — advice that is
    /// simply wrong for the first, whose 2.5 GB is already on disk.</summary>
    private string? _modelLoadError;

    /// <summary>The running tray app. The dashboard reads it to start the engine
    /// and to ask whether starting it is even possible on this install.</summary>
    internal static TrayApp? Shared { get; private set; }

    /// <summary>Set by first-run setup while it is asking the user to press the
    /// shortcut. Returning true swallows the press.</summary>
    internal Func<bool>? HotkeyInterceptor { get; set; }

    /// <summary>Whether the configured shortcut is actually ours. False means
    /// another app owns the combination and the key will do nothing.</summary>
    internal bool HotkeyRegistered => _hotkey.IsRegistered;

    /// <summary>Current recording/dictation state. Setting it refreshes the
    /// tray icon and status menu text, mirroring the macOS <c>didSet</c>.</summary>
    private State CurrentState
    {
        get => _state;
        set { _state = value; UpdateIcon(); UpdateStatusText(); }
    }

    // Status menu items kept as fields so we can update their text.
    private ToolStripMenuItem _statusItem = new("(disabled)") { Enabled = false };
    private ToolStripMenuItem _lastItem = new("Last: (nothing yet)") { Enabled = false };
    private ToolStripMenuItem _correctionsItem = new("Dictionary");
    private readonly ToolStripDropDown _correctionsMenu = new ToolStripDropDownMenu();
    private readonly ToolStripMenuItem _toggleItem = new("Toggle Dictation");

    /// <summary>The shortcut as the user has it right now. Everything that names
    /// the hotkey reads this, so rebinding it in Settings updates the tray menu,
    /// the status line and the recording overlay together — rather than leaving
    /// three places claiming Alt+Space long after it stopped being true.</summary>
    private static string HotkeyLabel =>
        KeyCombo.Display(Preferences.Instance.HotkeyCode, Preferences.Instance.HotkeyModifiers);

    public TrayApp()
    {
        _ui = SynchronizationContext.Current ?? throw new InvalidOperationException(
            "TrayApp must be constructed on the UI thread.");
        Shared = this;
        BuildMenu();
        UpdateIcon();
        UpdateStatusText();
        UpdateHotkeyLabels();

        _hotkey.HotkeyPressed += (s, e) =>
        {
            // First-run setup borrows the shortcut to prove it works. A press
            // there must not also start a dictation — at that point there is
            // usually no model yet, so it would only produce a refusal.
            if (HotkeyInterceptor?.Invoke() == true) return;
            ToggleRecording();
        };
        var prefs = Preferences.Instance;
        // Logged either way. A shortcut another app already owns fails here and
        // then does nothing for the rest of the session; the dashboard now shows
        // that, and the log is where it can be traced back to startup.
        if (!_hotkey.Register(prefs.HotkeyCode, prefs.HotkeyModifiers))
        {
            AppLog.Log($"Hotkey {KeyCombo.Display(prefs.HotkeyCode, prefs.HotkeyModifiers)} "
                       + "is owned by another app — dictation shortcut inactive");
        }

        _toneHotkey.HotkeyPressed += (s, e) => CycleTone();
        SyncToneHotkey();

        // In installed mode (frozen sidecar present), spawn it now so the user
        // doesn't have to launch it separately. In dev mode this is a no-op and
        // the user runs the sidecar manually, exactly as documented.
        if (_sidecar.IsAvailable)
        {
            AppLog.Log("Frozen sidecar found — starting it now");
            _sidecar.EnsureRunning();
        }
        else
        {
            AppLog.Log("No frozen sidecar at install path — assuming dev mode (run sidecar manually)");
        }

        // Re-register when the hotkey changes in Settings.
        prefs.PropertyChanged += (s, e) =>
        {
            if (e.PropertyName == nameof(Preferences.HotkeyCode) ||
                e.PropertyName == nameof(Preferences.HotkeyModifiers))
            {
                var p = Preferences.Instance;
                var combo = KeyCombo.Display(p.HotkeyCode, p.HotkeyModifiers);
                // The result matters: RegisterHotKey fails outright when another
                // app already owns the combination, and the log claiming success
                // either way was the only place this could have been noticed.
                AppLog.Log(_hotkey.Reregister(p.HotkeyCode, p.HotkeyModifiers)
                    ? $"Hotkey re-registered: {combo}"
                    : $"Hotkey {combo} is owned by another app — dictation shortcut inactive");
                UpdateHotkeyLabels();
            }
            else if (e.PropertyName == nameof(Preferences.ToneHotkeyEnabled) ||
                     e.PropertyName == nameof(Preferences.ToneHotkeyCode) ||
                     e.PropertyName == nameof(Preferences.ToneHotkeyModifiers))
            {
                SyncToneHotkey();
            }
            else if (e.PropertyName == nameof(Preferences.Tone))
            {
                RefreshToneMenu();
            }
        };

        _healthTimer.Interval = 3000;
        _healthTimer.Tick += (s, e) => _ = CheckHealth();
        _healthTimer.Start();
        _ = CheckHealth();

        // A first run gets the setup wizard rather than a tray icon and no idea
        // what to do next. ShowOnboarding posts to the UI context instead of
        // showing inline, because the message loop has not started yet at this
        // point in construction and a form shown now would not pump.
        if (!Preferences.Instance.OnboardingCompleted)
        {
            AppLog.Log("First run — showing setup");
            ShowOnboarding();
        }
    }

    // --- Tray menu ----------------------------------------------------------------

    // MARK: - Tone

    /// <summary>Register or re-register the tone hotkey to match the setting.
    /// Unlike the dictation hotkey there is no permission to wait for, so this
    /// only has to run when the setting or the combination changes.</summary>
    private void SyncToneHotkey()
    {
        var prefs = Preferences.Instance;
        if (!prefs.ToneHotkeyEnabled)
        {
            _toneHotkey.Unregister();
            return;
        }
        var combo = KeyCombo.Display(prefs.ToneHotkeyCode, prefs.ToneHotkeyModifiers);
        AppLog.Log(_toneHotkey.Reregister(prefs.ToneHotkeyCode, prefs.ToneHotkeyModifiers)
            ? $"Tone hotkey registered: {combo}"
            : $"Tone hotkey {combo} is owned by another app — tone shortcut inactive");
    }

    /// <summary>Advance to the next voice and show it. The tone hotkey calls
    /// exactly this; the menu is the same action by another route, so the two can
    /// never disagree about what "next" means.</summary>
    private void CycleTone() => Announce(Preferences.Instance.CycleTone());

    private void Announce(Tone tone)
    {
        _overlay.AnnounceTone(tone);
        RefreshToneMenu();
        AppLog.Log($"Tone set to {tone.Label}");
    }

    private void RefreshToneMenu()
    {
        var current = Preferences.Instance.Tone;
        _toneItem.Text = $"Tone: {current.Label}";

        var items = _toneItem.DropDown.Items;
        items.Clear();
        // A voice is applied by the cleanup model, so with cleanup off there is
        // no pass to apply it in. Saying so beats a menu that looks live and
        // changes nothing about the pasted text.
        if (!Preferences.Instance.CleanupEnabled)
        {
            items.Add(new ToolStripMenuItem("Cleanup is off — tone has no effect") { Enabled = false });
            items.Add(new ToolStripSeparator());
        }
        foreach (var tone in Tone.All)
        {
            var captured = tone;
            var item = new ToolStripMenuItem(tone.Label)
            {
                Checked = ReferenceEquals(tone, current),
                CheckOnClick = false,
            };
            item.Click += (s, e) =>
            {
                // Deferred: Announce rebuilds this very menu, and clearing the
                // collection from inside a click on one of its own items is
                // fragile. Let the click finish first.
                _ui.Post(_ =>
                {
                    Preferences.Instance.Tone = captured;
                    Announce(captured);
                }, null);
            };
            items.Add(item);
        }
    }

    private void BuildMenu()
    {
        var menu = new ContextMenuStrip();

        var titleItem = new ToolStripMenuItem("SunoFlow") { Enabled = false };
        menu.Items.Add(titleItem);
        menu.Items.Add(_statusItem);
        menu.Items.Add(_lastItem);
        menu.Items.Add(new ToolStripSeparator());

        _toggleItem.Click += (s, e) => ToggleRecording();
        menu.Items.Add(_toggleItem);

        menu.Items.Add(new ToolStripSeparator());
        // The current voice always has somewhere to be read. A colour on the
        // pill says a tone changed; it cannot say which one is in force now,
        // and the pill is only on screen for a moment.
        _toneItem.DropDown = new ToolStripDropDownMenu();
        menu.Items.Add(_toneItem);
        RefreshToneMenu();

        menu.Items.Add(new ToolStripSeparator());
        _correctionsItem.DropDown = _correctionsMenu;
        _correctionsItem.DropDown.Opening += (s, e) => _ = RefreshCorrectionsMenu();
        menu.Items.Add(_correctionsItem);

        var setupItem = new ToolStripMenuItem("Run setup again…");
        setupItem.Click += (s, e) => ShowOnboarding();
        menu.Items.Add(setupItem);

        var settingsItem = new ToolStripMenuItem("Settings…");
        settingsItem.Click += (s, e) => OpenSettings();
        menu.Items.Add(settingsItem);

        menu.Items.Add(new ToolStripSeparator());
        var quitItem = new ToolStripMenuItem("Quit SunoFlow");
        quitItem.Click += (s, e) => Application.Exit();
        menu.Items.Add(quitItem);

        _tray.Icon = LoadIcon("tray-idle.ico");
        _tray.Text = "SunoFlow";
        _tray.ContextMenuStrip = menu;
        _tray.Visible = true;
        _tray.DoubleClick += (s, e) => ToggleRecording();
    }

    private async Task RefreshCorrectionsMenu()
    {
        var corrections = await TranscriptionClient.FetchCorrectionsAsync();
        _correctionsMenu.Items.Clear();
        _correctionsItem.Text = corrections.Length == 0
            ? "Dictionary"
            : $"Dictionary ({corrections.Length})";

        if (corrections.Length == 0)
        {
            var none = new ToolStripMenuItem("Empty — edit pasted text to teach it a spelling") { Enabled = false };
            _correctionsMenu.Items.Add(none);
            return;
        }

        var header = new ToolStripMenuItem("Click an item to remove it:") { Enabled = false };
        _correctionsMenu.Items.Add(header);

        foreach (var c in corrections)
        {
            // Only shorthand is tagged. Spellings are the default and the bulk of
            // the list, so labelling them too would be noise in a menu this size.
            var kindTag = c.ResolvedKind == TranscriptionClient.CorrectionKind.Expansion
                ? "  · Shorthand" : "";
            var suffix = c.Count > 1 ? $"  (×{c.Count})" : "";
            var item = new ToolStripMenuItem($"“{c.From}” → “{c.To}”{suffix}{kindTag}") { Tag = c.Key };
            item.Click += async (s, e) =>
            {
                var key = (string)((ToolStripMenuItem)s!).Tag!;
                await TranscriptionClient.DeleteCorrectionAsync(key);
                await RefreshCorrectionsMenu();
            };
            _correctionsMenu.Items.Add(item);
        }

        _correctionsMenu.Items.Add(new ToolStripSeparator());
        var clear = new ToolStripMenuItem("Clear All");
        clear.Click += async (s, e) =>
        {
            await TranscriptionClient.ClearCorrectionsAsync();
            await RefreshCorrectionsMenu();
        };
        _correctionsMenu.Items.Add(clear);
    }

    // --- Health polling ------------------------------------------------------------

    private async Task CheckHealth()
    {
        var health = await TranscriptionClient.HealthDetailAsync();
        _ui.Post(_ =>
        {
            // Tracked even mid-dictation: a download that finishes while the
            // user is talking should unblock the next press, not the one after.
            _modelLoaded = health?.ModelLoaded ?? false;
            _modelLoadError = string.IsNullOrWhiteSpace(health?.LoadError) ? null : health!.LoadError;
            if (CurrentState is State.Recording or State.Processing) return;
            if (health != null)
            {
                CurrentState = State.Idle;
            }
            else
            {
                CurrentState = State.SidecarOffline;
                // In installed mode the tray app keeps the sidecar alive (the
                // Windows counterpart of the macOS LaunchAgent KeepAlive). In
                // dev mode this is a no-op.
                _sidecar.EnsureRunning();
            }
        }, null);
    }

    // --- Recording flow -----------------------------------------------------------

    private System.Windows.Forms.Timer? _levelTimer;

    private void ToggleRecording()
    {
        AppLog.Log($"ToggleRecording called, state={_state}");
        switch (_state)
        {
            case State.SidecarOffline:
                SystemSounds.Beep.Play();
                break;
            case State.Processing:
                // Never leave the user stuck: a press while processing cancels to idle.
                AppLog.Log("Press during processing — cancelling back to idle");
                _overlay.HideOverlay();
                CurrentState = State.Idle;
                break;
            case State.Idle:
                StartRecording();
                break;
            case State.Recording:
                StopAndTranscribe();
                break;
        }
    }

    private void StartRecording()
    {
        // SunoFlow is a subscription product: without a connected account there
        // is no device key, nothing would authenticate to the cleanup service,
        // and the sidecar would refuse the dictation anyway. Say so up front
        // rather than recording something we cannot finish.
        if (AccountManager.Shared.DeviceKey == null)
        {
            SystemSounds.Beep.Play();
            AppLog.Log("Dictation blocked — no account connected on this PC");
            _lastItem.Text = "Connect your account to dictate";
            OpenSettings();
            return;
        }

        // The model is what turns speech into words. Without it the sidecar
        // answers every clip with an empty transcript, so a press would record,
        // upload and then paste nothing at all — a failure with no symptom.
        // Say so, and open the page that fixes it.
        if (!_modelLoaded)
        {
            SystemSounds.Beep.Play();
            if (_modelLoadError != null)
            {
                // Downloaded, and it will not start. Sending this user to
                // "download the model" is advice they have already taken.
                AppLog.Log($"Dictation blocked — speech model failed to load: {_modelLoadError}");
                _lastItem.Text = "The speech model won't start";
            }
            else
            {
                AppLog.Log("Dictation blocked — speech model not downloaded");
                _lastItem.Text = "Download the speech model to dictate";
            }
            OpenSettings(onModelPage: true);
            return;
        }

        // Before recording the next utterance, learn from any edits the user
        // made to the previously pasted text.
        _editLearner.CaptureIfNeeded();
        try
        {
            _recorder = new AudioRecorder(Preferences.Instance.MicDeviceId);
            _ = _recorder.StartRecording();
            // Kicked off before the overlay goes up, so the overlay's own words
            // are less likely to end up in the OCR.
            // The card is offering a transcript the user has moved on from.
            _card?.DismissCard();
            StartScreenCapture();
            // Cheap and synchronous — two Win32 calls, no permission, no pixels.
            // Gated on cleanup alone: with cleanup off there is no request for it
            // to travel on.
            _appContext = Preferences.Instance.CleanupEnabled
                ? ForegroundApp.Capture()
                : ForegroundApp.Snapshot.Empty;
            CurrentState = State.Recording;
            _overlay.Show(DictationOverlay.Mode.Recording);
            _maxRecTimer?.Dispose();
            _maxRecTimer = new System.Windows.Forms.Timer { Interval = Preferences.Instance.MaxRecordingSeconds * 1000 };
            _maxRecTimer.Tick += (s, e) =>
            {
                if (CurrentState == State.Recording)
                {
                    AppLog.Log("Max recording duration reached — auto-stopping");
                    StopAndTranscribe();
                }
            };
            _maxRecTimer.Start();

            // Animate the overlay from the capture thread's level updates.
            _levelTimer?.Dispose();
            _levelTimer = new System.Windows.Forms.Timer { Interval = 80 };
            _levelTimer.Tick += (s, e) =>
            {
                if (CurrentState == State.Recording) _overlay.UpdateLevel(_recorder.CurrentLevel);
            };
            _levelTimer.Start();
        }
        catch (Exception ex)
        {
            SystemSounds.Beep.Play();
            AppLog.Log($"Failed to start recording: {ex.Message}");
        }
    }

    private async void StopAndTranscribe()
    {
        _maxRecTimer?.Stop();
        _maxRecTimer?.Dispose();
        _maxRecTimer = null;
        _levelTimer?.Stop();
        _levelTimer?.Dispose();
        _levelTimer = null;

        var fileURL = _recorder.CurrentFile;
        if (fileURL == null)
        {
            _overlay.HideOverlay();
            _screenCapture = null;
            _appContext = ForegroundApp.Snapshot.Empty;
            CurrentState = State.Idle;
            return;
        }
        _recorder.StopRecording();
        CurrentState = State.Processing;
        _overlay.UpdateMode(DictationOverlay.Mode.Processing);

        // Read the text just before the cursor while the field is still focused
        // and unmodified, so the cleanup pass has the names, terminology and
        // half-finished sentence already on screen to match. Best-effort: an
        // unreadable field (or any password field) simply yields nothing.
        var context = FocusedField.TextBeforeCursor();
        if (context.Length > 0)
            AppLog.Log($"Captured {context.Length} chars of cursor context");

        // Screen-context OCR, started back when recording began, so by now it has
        // almost always finished: awaiting it collects a result that is usually
        // already sitting there, and waits out the remainder only when the
        // dictation was too short for the capture to land. Null means this
        // dictation is not collecting screen context at all.
        string screenContext = "";
        byte[]? screenImage = null;
        var capture = _screenCapture;
        _screenCapture = null;
        if (capture is not null)
        {
            // CaptureAndRecognizeAsync swallows its own failures and yields an
            // empty result, so this should never throw — but StopAndTranscribe is
            // async void, where an escaping exception takes the process with it
            // rather than failing one dictation. Too cheap a guard to leave off.
            try
            {
                var result = await capture;
                screenContext = result.Words;
                screenImage = result.ImageJpeg;
                if (!string.IsNullOrEmpty(screenContext))
                    AppLog.Log($"Captured {screenContext.Length} chars of screen OCR context");
                else if (screenImage is not null)
                    AppLog.Log("Screen OCR found nothing — sending screenshot as fallback context");
            }
            catch (Exception ex)
            {
                AppLog.Log($"Screen context capture failed: {ex.Message}");
            }
        }
        var app = _appContext;
        _appContext = ForegroundApp.Snapshot.Empty;
        if (!app.IsEmpty)
            AppLog.Log($"Dictating into {(app.Id.Length == 0 ? "?" : app.Id)}");
        SendForTranscription(fileURL, context, screenContext, app, screenImage);
    }

    /// <summary>Starts the screen capture + OCR for the dictation just beginning.
    ///
    /// Screen context costs a screenshot, a downscale, a pixel copy and an OCR
    /// pass. Run when the user <i>stops</i> speaking, all of it sits between
    /// their last word and the pasted text — which is where it used to sit, and
    /// the dictation waited on every millisecond of it. Run when they
    /// <i>start</i>, it happens while they are still talking and is finished by
    /// the time anything needs it. The screen someone is dictating into barely
    /// changes across one utterance, which is what makes the earlier snapshot
    /// just as good a reference for the cleanup model.
    ///
    /// Gated only on cleanup: the words go to the cleanup LLM, so there is no
    /// point capturing them with cleanup switched off. Screen context is
    /// always-on otherwise (the Windows analogue of the macOS always-on screen
    /// capture) and soft-fails to empty on its own when no OCR pack is present.
    /// Leaving <c>_screenCapture</c> null means this dictation carries cursor
    /// context only.</summary>
    private void StartScreenCapture()
    {
        _screenCapture = null;
        var prefs = Preferences.Instance;
        if (!prefs.CleanupEnabled) return;

        // Off the UI thread: the capture, the downscale and the pixel copy are
        // all synchronous, and running them here would freeze the message pump —
        // including the overlay that is about to appear.
        //
        // The task is deliberately not awaited here. An abandoned one (the user
        // cancels, or the clip has no audio) needs no observation:
        // CaptureAndRecognizeAsync catches everything and yields an empty result,
        // so it cannot fault and leave an unobserved exception behind.
        _screenCapture = Task.Run(ScreenContext.CaptureAndRecognizeAsync);
    }

    private void SendForTranscription(
        string wavPath, string context, string screenContext, ForegroundApp.Snapshot app,
        byte[]? screenImageJpeg)
    {
        var prefs = Preferences.Instance;
        Task.Run(async () =>
        {
            var outcome = await TranscriptionClient.TranscribeAsync(
                wavPath, context, screenContext, app, prefs.Tone.Id, prefs.CleanupEnabled,
                screenImageJpeg);
            _ui.Post(_ =>
            {
                // If the user cancelled while we were transcribing, drop the result.
                if (CurrentState != State.Processing)
                {
                    TryDelete(wavPath);
                    return;
                }
                _overlay.HideOverlay();
                CurrentState = State.Idle;
                if (outcome.NotEntitled != null)
                {
                    // Nothing is pasted. The account has lapsed, so this is a
                    // stop, not a degraded result — say so and point at the
                    // place it can be fixed.
                    SystemSounds.Beep.Play();
                    AccountManager.Shared.NoteEntitlementProblem(outcome.NotEntitled);
                    ShowDictationBlocked(outcome.NotEntitledCode);
                }
                else if (outcome.Result != null)
                {
                    // Served, so the account is in good standing: clear any
                    // stale lapse notice and re-arm it for a future one.
                    AccountManager.Shared.ClearEntitlementNotice();
                    _shownLapseNotice = false;
                    HandleTranscript(outcome.Result);
                }
                else
                {
                    SystemSounds.Beep.Play();
                    AppLog.Log("Transcription request failed");
                }
                TryDelete(wavPath);
            }, null);
        });
    }

    private void HandleTranscript(TranscriptionClient.TranscriptionResult transcription)
    {
        var cleaned = transcription.Cleaned.Trim();
        AppLog.Log($"Transcript received — raw {transcription.Raw.Length} chars, cleaned {cleaned.Length} chars");

        if (string.IsNullOrEmpty(cleaned))
        {
            AppLog.Log("Transcript is EMPTY — nothing to insert");
            SystemSounds.Beep.Play();
            _lastItem.Text = "Last: (empty — no speech detected)";
            return;
        }

        var preview = cleaned.Length > 60 ? cleaned[..60] + "…" : cleaned;
        _lastTranscript = cleaned;
        _lastItem.Text = $"Last: {preview}";

        // Pasting into something that cannot take text loses the transcript
        // silently, which reads as dictation having failed. Ask what has focus
        // first, and when there is no target, offer the text instead.
        //
        // There is no accessibility-permission branch here, unlike the Mac:
        // SendInput needs no grant, so the "cannot press Ctrl+V at all" case
        // that gives the macOS card its second reason does not exist on Windows.
        if (Preferences.Instance.OfferCopyWhenUnfocused &&
            FocusInspector.Current() == InsertionTarget.NotEditable)
        {
            _lastItem.Text = $"Last (nothing focused — copy it): {preview}";
            AppLog.Log("No editable target — offering the transcript to copy");
            _card ??= new TranscriptCard();
            _card.Present(cleaned, TranscriptCard.Reason.NoFocus);
            return;
        }

        // Insert via clipboard + Ctrl+V. If it fails the user can re-paste from
        // the clipboard, which we leave populated.
        TextInjector.Insert(cleaned);
        AppLog.Log($"Inserted via paste ({cleaned.Length} chars)");
        // Snapshot the field so we can learn from any edits the user makes.
        _editLearner.NoteInsertion();
    }

    /// <summary>Tells the user why nothing was typed.
    ///
    /// Only surfaces the window once per lapse, so repeated hotkey presses do
    /// not keep yanking Settings to the front.</summary>
    private void ShowDictationBlocked(string code)
    {
        // An outage and a lapsed subscription both stop dictation, but they are
        // not the same news and must not read the same in the tray.
        var summary = code == "unreachable"
            ? "Paused — can't reach SunoFlow"
            : "Paused — subscription inactive";
        _lastItem.Text = summary;
        _statusItem.Text = $"Status: {summary.ToLowerInvariant()}";
        // The icon carries the news as well: the tray is where the user is looking
        // when nothing appeared in their document.
        _tray.Icon = LoadIcon("tray-offline.ico");
        _tray.Text = $"SunoFlow — {summary}";
        if (_shownLapseNotice) return;
        _shownLapseNotice = true;
        OpenSettings();
    }

    private bool _shownLapseNotice;

    // --- UI updates ---------------------------------------------------------------

    private void UpdateStatusText()
    {
        _statusItem.Text = _state switch
        {
            State.SidecarOffline => "Status: sidecar offline (start the sidecar)",
            State.Idle when AccountManager.Shared.DeviceKey == null
                => "Status: connect your account to dictate",
            State.Idle when !_modelLoaded && _modelLoadError != null
                => "Status: the speech model won't start — open the dashboard",
            State.Idle when !_modelLoaded
                => "Status: download the speech model to dictate",
            State.Idle when !_hotkey.IsRegistered
                => $"Status: {HotkeyLabel} is taken by another app — pick a new shortcut",
            State.Idle => $"Status: idle — press {HotkeyLabel} to dictate",
            State.Recording => $"Status: recording… press {HotkeyLabel} to stop",
            State.Processing => "Status: transcribing…",
            _ => "Status: unknown",
        };
    }

    private void UpdateHotkeyLabels()
    {
        _toggleItem.Text = $"Toggle Dictation ({HotkeyLabel})";
        UpdateStatusText();
    }

    private void UpdateIcon()
    {
        _tray.Icon = _state switch
        {
            State.SidecarOffline => LoadIcon("tray-offline.ico"),
            State.Idle => LoadIcon("tray-idle.ico"),
            State.Recording => LoadIcon("tray-recording.ico"),
            State.Processing => LoadIcon("tray-processing.ico"),
            _ => LoadIcon("tray-idle.ico"),
        };
    }

    private SettingsForm? _settings;
    private OnboardingForm? _onboarding;

    /// <summary>Bring the dashboard up. <paramref name="onModelPage"/> lands
    /// straight on Speech Model, for the case where a dictation was refused
    /// because the model is missing.</summary>
    /// <summary>Take a new shortcut now. Setup uses this when the configured one
    /// turns out to be owned by another app.</summary>
    internal bool RebindHotkey(int keyCode, int modifiers)
    {
        // Setting the preference is enough — the PropertyChanged handler above
        // re-registers. Doing it again here would take the same combo twice.
        Preferences.Instance.HotkeyCode = keyCode;
        Preferences.Instance.HotkeyModifiers = modifiers;
        return _hotkey.IsRegistered;
    }

    /// <summary>Bring up first-run setup. Kept reachable from the tray menu so
    /// someone who skipped it, or who is setting up a second PC, can walk the
    /// same path again rather than hunting through settings pages.</summary>
    internal void ShowOnboarding()
    {
        _ui.Post(_ =>
        {
            if (_onboarding is { IsDisposed: false })
            {
                if (_onboarding.WindowState == FormWindowState.Minimized)
                    _onboarding.WindowState = FormWindowState.Normal;
                _onboarding.Activate();
                return;
            }
            _onboarding = new OnboardingForm();
            _onboarding.FormClosed += (s, e) => _onboarding = null;
            _onboarding.Show();
        }, null);
    }

    internal void OpenSettings(bool onModelPage = false)
    {
        // May be invoked from the SingleInstance listener's threadpool thread.
        _ui.Post(_ =>
        {
            // One dashboard, brought forward. Opening a second copy would leave two
            // windows polling the same endpoints and disagreeing about the answers.
            if (_settings is { IsDisposed: false })
            {
                if (_settings.WindowState == FormWindowState.Minimized)
                    _settings.WindowState = FormWindowState.Normal;
                _settings.Activate();
                if (onModelPage) _settings.GoToModelPage();
                return;
            }
            _settings = new SettingsForm();
            _settings.FormClosed += (s, e) => _settings = null;
            _settings.Show();
            if (onModelPage) _settings.GoToModelPage();
        }, null);
    }

    /// <summary><see langword="true"/> when a bundled sidecar exists for us to
    /// start. In dev mode there is none and the dashboard hides the button rather
    /// than offering an action that would do nothing.</summary>
    internal bool CanStartEngine => _sidecar.IsAvailable;

    /// <summary>Starts the bundled sidecar if it isn't already up.</summary>
    internal void StartEngine()
    {
        AppLog.Log("Engine start requested from Settings");
        _sidecar.EnsureRunning();
        _ = CheckHealth();
    }

    // --- Helpers ------------------------------------------------------------------

    private static void TryDelete(string path)
    {
        try { File.Delete(path); } catch { /* best-effort */ }
    }

    /// <summary>The app icon — the brand mark on the violet chip — for windows.</summary>
    internal static Icon AppIcon => _appIcon ??= LoadIcon("app-icon.ico");
    private static Icon? _appIcon;

    /// <summary>Load a tray icon from the embedded resource.</summary>
    private static Icon LoadIcon(string name)
    {
        var asm = Assembly.GetExecutingAssembly();
        var fullName = $"SunoFlow.Assets.{name}";
        using var stream = asm.GetManifestResourceStream(fullName);
        if (stream != null) return new Icon(stream);
        // Fallback to the default system icon if the resource is missing (dev build).
        return SystemIcons.Application;
    }

    public void Dispose()
    {
        Shared = null;
        _healthTimer.Stop();
        _healthTimer.Dispose();
        _maxRecTimer?.Dispose();
        _levelTimer?.Dispose();
        _overlay.Dispose();
        _hotkey.Dispose();
        _toneHotkey.Dispose();
        _card?.Dispose();
        // SidecarSupervisor.Dispose() intentionally leaves the sidecar running.
        _sidecar.Dispose();
        if (_recorder.IsRecording) _recorder.StopRecording();
        _tray.Visible = false;
        _tray.Dispose();
    }
}
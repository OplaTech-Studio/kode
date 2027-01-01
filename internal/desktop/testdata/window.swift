// The small window that the contract tests work in, made for macOS. It shows what an
// adapter has to find, says in its last line what was done to it, and never comes to the
// front by itself.
import AppKit

final class Main: NSObject, NSApplicationDelegate {
  let window = NSWindow(contentRect: NSRect(x: 30, y: 30, width: 320, height: 420), styleMask: [.titled], backing: .buffered, defer: false)
  let name = NSTextField(string: ""), secret = NSSecureTextField(string: "hunter2"), said = NSTextField(labelWithString: "nothing yet")
  let note = NSTextView(frame: NSRect(x: 0, y: 0, width: 280, height: 60))
  lazy var urgent = NSButton(checkboxWithTitle: "Urgent", target: self, action: #selector(other))
  lazy var off = NSButton(title: "Later", target: self, action: #selector(other))
  lazy var short = NSButton(title: "Remove me", target: self, action: #selector(remove))

  func say(_ s: String) { said.stringValue = s + (NSApp.isActive || window.isKeyWindow ? " AND CAME TO THE FRONT" : "") }
  @objc func save() { say("saved " + name.stringValue) }
  @objc func other(_ b: NSButton) { say("pressed " + b.title) }
  @objc func remove() { short.removeFromSuperview(); say("removed") }
  lazy var milk = group("Milk")
  @objc func export() { say("exported") }
  @objc func ask() {
    let sheet = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 200, height: 80), styleMask: [.titled], backing: .buffered, defer: false)
    let ok = NSButton(title: "Agree", target: self, action: #selector(agree))
    sheet.contentView = NSStackView(views: [NSTextField(labelWithString: "Are you sure?"), ok])
    window.beginSheet(sheet)
  }
  @objc func agree() { if let s = window.attachedSheet { window.endSheet(s) }; say("agreed") }

  func group(_ title: String) -> NSView {
    let b = NSButton(title: "Open", target: self, action: #selector(openIn)), box = NSStackView(views: [NSTextField(labelWithString: title), b])
    b.identifier = NSUserInterfaceItemIdentifier(title)
    box.setAccessibilityElement(true); box.setAccessibilityRole(.group); box.setAccessibilityLabel(title)
    return box
  }
  @objc func swap() { milk.setAccessibilityLabel("Eggs"); say("swapped") }
  @objc func openIn(_ b: NSButton) { say("opened " + b.identifier!.rawValue) }

  func applicationDidFinishLaunching(_: Notification) {
    window.title = "kode contract"
    name.setAccessibilityLabel("Name"); secret.setAccessibilityLabel("Password"); note.setAccessibilityLabel("Note"); off.isEnabled = false
    let hidden = NSButton(title: "Hidden", target: self, action: #selector(other)); hidden.isHidden = true
    let views = [name, secret, note, urgent, NSButton(title: "Save", target: self, action: #selector(save)), off, NSButton(title: "Ask…", target: self, action: #selector(ask)), short, hidden, milk, group("Bread"), NSButton(title: "Swap", target: self, action: #selector(swap)), said]
    let stack = NSStackView(views: views); stack.orientation = .vertical; window.contentView = stack
    let bar = NSMenu(), first = NSMenuItem(), file = NSMenuItem(title: "File", action: nil, keyEquivalent: "")
    first.submenu = NSMenu(); file.submenu = NSMenu(title: "File")
    for twin in ["Bán", "Bạn"] { file.submenu!.addItem(withTitle: twin, action: #selector(export), keyEquivalent: "").target = self }
    let far = first.submenu!.addItem(withTitle: "Dịch vụ", action: nil, keyEquivalent: ""); far.submenu = NSMenu(); far.submenu!.addItem(withTitle: "Gửi đi", action: #selector(export), keyEquivalent: "").target = self
    first.submenu!.addItem(withTitle: "About", action: #selector(export), keyEquivalent: "").target = self
    let item = file.submenu!.addItem(withTitle: "Export…", action: #selector(export), keyEquivalent: ""); item.target = self
    bar.addItem(first); bar.addItem(file); NSApp.mainMenu = bar
    window.orderBack(nil)
    DispatchQueue.main.asyncAfter(deadline: .now() + 90) { exit(0) } // whatever becomes of the test
  }
}

let app = NSApplication.shared, delegate = Main()
app.delegate = delegate
app.setActivationPolicy(.accessory)
app.run()

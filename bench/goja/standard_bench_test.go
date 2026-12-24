package gojabench

import (
	"testing"

	"github.com/dop251/goja"
	"github.com/mjabbur/libcm/compiler"
)

// Canonical Richards OS kernel scheduler simulation (Martin Richards / V8 bench-v7 workload).
// Runs 1000 scheduling iterations per benchmark op and verifies exact queueCount (2322) & holdCount (928).
const richardsJS = `
(function() {
  var COUNT = 1000;
  var EXPECTED_QUEUE_COUNT = 2322;
  var EXPECTED_HOLD_COUNT = 928;

  var ID_IDLE = 0;
  var ID_WORKER = 1;
  var ID_HANDLER_A = 2;
  var ID_HANDLER_B = 3;
  var ID_DEVICE_A = 4;
  var ID_DEVICE_B = 5;
  var NUMBER_OF_IDS = 6;

  var KIND_DEVICE = 0;
  var KIND_WORK = 1;
  var DATA_SIZE = 4;

  var STATE_RUNNING = 0;
  var STATE_RUNNABLE = 1;
  var STATE_SUSPENDED = 2;
  var STATE_HELD = 4;
  var STATE_SUSPENDED_RUNNABLE = STATE_SUSPENDED | STATE_RUNNABLE;
  var STATE_NOT_HELD = ~STATE_HELD;

  function Packet(link, id, kind) {
    this.link = link;
    this.id = id;
    this.kind = kind;
    this.a1 = 0;
    this.a2 = new Array(DATA_SIZE);
  }
  Packet.prototype.addTo = function(queue) {
    this.link = null;
    if (queue == null) return this;
    var peek, next = queue;
    while ((peek = next.link) != null) next = peek;
    next.link = this;
    return queue;
  };

  function TaskControlBlock(link, id, priority, queue, task) {
    this.link = link;
    this.id = id;
    this.priority = priority;
    this.queue = queue;
    this.task = task;
    this.state = (queue == null) ? STATE_SUSPENDED : STATE_SUSPENDED_RUNNABLE;
  }
  TaskControlBlock.prototype.setRunning = function() { this.state = STATE_RUNNING; };
  TaskControlBlock.prototype.markAsNotHeld = function() { this.state = this.state & STATE_NOT_HELD; };
  TaskControlBlock.prototype.markAsHeld = function() { this.state = this.state | STATE_HELD; };
  TaskControlBlock.prototype.isHeldOrSuspended = function() {
    return (this.state & STATE_HELD) != 0 || (this.state == STATE_SUSPENDED);
  };
  TaskControlBlock.prototype.markAsSuspended = function() { this.state = this.state | STATE_SUSPENDED; };
  TaskControlBlock.prototype.markAsRunnable = function() { this.state = this.state | STATE_RUNNABLE; };
  TaskControlBlock.prototype.run = function() {
    var packet;
    if (this.state == STATE_SUSPENDED_RUNNABLE) {
      packet = this.queue;
      this.queue = packet.link;
      this.state = (this.queue == null) ? STATE_RUNNING : STATE_RUNNABLE;
    } else {
      packet = null;
    }
    return this.task.run(packet);
  };
  TaskControlBlock.prototype.checkPriorityAdd = function(task, packet) {
    if (this.queue == null) {
      this.queue = packet;
      this.markAsRunnable();
      if (this.priority > task.priority) return this;
    } else {
      this.queue = packet.addTo(this.queue);
    }
    return task;
  };

  function Scheduler() {
    this.queueCount = 0;
    this.holdCount = 0;
    this.blocks = new Array(NUMBER_OF_IDS);
    this.list = null;
    this.currentTcb = null;
    this.currentId = null;
  }
  Scheduler.prototype.addTask = function(id, priority, queue, task) {
    this.currentTcb = new TaskControlBlock(this.list, id, priority, queue, task);
    this.list = this.currentTcb;
    this.blocks[id] = this.currentTcb;
  };
  Scheduler.prototype.addIdleTask = function(id, priority, queue, count) {
    this.addTask(id, priority, queue, new IdleTask(this, 1, count));
    this.currentTcb.setRunning();
  };
  Scheduler.prototype.addWorkerTask = function(id, priority, queue) {
    this.addTask(id, priority, queue, new WorkerTask(this, ID_HANDLER_A, 0));
  };
  Scheduler.prototype.addHandlerTask = function(id, priority, queue) {
    this.addTask(id, priority, queue, new HandlerTask(this));
  };
  Scheduler.prototype.addDeviceTask = function(id, priority, queue) {
    this.addTask(id, priority, queue, new DeviceTask(this));
  };
  Scheduler.prototype.schedule = function() {
    this.currentTcb = this.list;
    while (this.currentTcb != null) {
      if (this.currentTcb.isHeldOrSuspended()) {
        this.currentTcb = this.currentTcb.link;
      } else {
        this.currentId = this.currentTcb.id;
        this.currentTcb = this.currentTcb.run();
      }
    }
  };
  Scheduler.prototype.release = function(id) {
    var tcb = this.blocks[id];
    if (tcb == null) return tcb;
    tcb.markAsNotHeld();
    return (tcb.priority > this.currentTcb.priority) ? tcb : this.currentTcb;
  };
  Scheduler.prototype.holdCurrent = function() {
    this.holdCount++;
    this.currentTcb.markAsHeld();
    return this.currentTcb.link;
  };
  Scheduler.prototype.suspendCurrent = function() {
    this.currentTcb.markAsSuspended();
    return this.currentTcb;
  };
  Scheduler.prototype.queue = function(packet) {
    var t = this.blocks[packet.id];
    if (t == null) return t;
    this.queueCount++;
    packet.link = null;
    packet.id = this.currentId;
    return t.checkPriorityAdd(this.currentTcb, packet);
  };

  function IdleTask(scheduler, v1, count) {
    this.scheduler = scheduler;
    this.v1 = v1;
    this.count = count;
  }
  IdleTask.prototype.run = function() {
    this.count--;
    if (this.count == 0) return this.scheduler.holdCurrent();
    if ((this.v1 & 1) == 0) {
      this.v1 = this.v1 >> 1;
      return this.scheduler.release(ID_DEVICE_A);
    } else {
      this.v1 = (this.v1 >> 1) ^ 0xD008;
      return this.scheduler.release(ID_DEVICE_B);
    }
  };

  function DeviceTask(scheduler) {
    this.scheduler = scheduler;
    this.v1 = null;
  }
  DeviceTask.prototype.run = function(packet) {
    if (packet == null) {
      if (this.v1 == null) return this.scheduler.suspendCurrent();
      var v = this.v1;
      this.v1 = null;
      return this.scheduler.queue(v);
    } else {
      this.v1 = packet;
      return this.scheduler.holdCurrent();
    }
  };

  function WorkerTask(scheduler, v1, v2) {
    this.scheduler = scheduler;
    this.v1 = v1;
    this.v2 = v2;
  }
  WorkerTask.prototype.run = function(packet) {
    if (packet == null) return this.scheduler.suspendCurrent();
    this.v1 = (this.v1 == ID_HANDLER_A) ? ID_HANDLER_B : ID_HANDLER_A;
    packet.id = this.v1;
    packet.a1 = 0;
    for (var i = 0; i < DATA_SIZE; i++) {
      this.v2++;
      if (this.v2 > 26) this.v2 = 1;
      packet.a2[i] = this.v2;
    }
    return this.scheduler.queue(packet);
  };

  function HandlerTask(scheduler) {
    this.scheduler = scheduler;
    this.v1 = null;
    this.v2 = null;
  }
  HandlerTask.prototype.run = function(packet) {
    if (packet != null) {
      if (packet.kind == KIND_WORK) {
        this.v1 = packet.addTo(this.v1);
      } else {
        this.v2 = packet.addTo(this.v2);
      }
    }
    if (this.v1 != null) {
      var count = this.v1.a1;
      var v;
      if (count < DATA_SIZE) {
        if (this.v2 != null) {
          v = this.v2;
          this.v2 = this.v2.link;
          v.a1 = this.v1.a2[count];
          this.v1.a1 = count + 1;
          return this.scheduler.queue(v);
        }
      } else {
        v = this.v1;
        this.v1 = this.v1.link;
        return this.scheduler.queue(v);
      }
    }
    return this.scheduler.suspendCurrent();
  };

  var scheduler = new Scheduler();
  scheduler.addIdleTask(ID_IDLE, 0, null, COUNT);
  var queue = new Packet(null, ID_WORKER, KIND_WORK);
  queue = new Packet(queue, ID_WORKER, KIND_WORK);
  scheduler.addWorkerTask(ID_WORKER, 1000, queue);

  queue = new Packet(null, ID_DEVICE_A, KIND_DEVICE);
  queue = new Packet(queue, ID_DEVICE_A, KIND_DEVICE);
  queue = new Packet(queue, ID_DEVICE_A, KIND_DEVICE);
  scheduler.addHandlerTask(ID_HANDLER_A, 2000, queue);

  queue = new Packet(null, ID_DEVICE_B, KIND_DEVICE);
  queue = new Packet(queue, ID_DEVICE_B, KIND_DEVICE);
  queue = new Packet(queue, ID_DEVICE_B, KIND_DEVICE);
  scheduler.addHandlerTask(ID_HANDLER_B, 3000, queue);

  scheduler.addDeviceTask(ID_DEVICE_A, 4000, null);
  scheduler.addDeviceTask(ID_DEVICE_B, 5000, null);

  scheduler.schedule();
  if (scheduler.queueCount !== EXPECTED_QUEUE_COUNT || scheduler.holdCount !== EXPECTED_HOLD_COUNT) {
    throw new Error("Richards mismatch: q=" + scheduler.queueCount + " h=" + scheduler.holdCount);
  }
  return scheduler.queueCount;
})();
`

// Canonical DeltaBlue one-way constraint solver (Maloney & Wolczko / V8 bench-v7 workload).
// Runs chainTest(50) + projectionTest(50) and verifies every constraint solution.
const deltaBlueJS = `
(function() {
  function Strength(strengthValue, name) {
    this.strengthValue = strengthValue;
    this.name = name;
  }
  Strength.stronger = function(s1, s2) { return s1.strengthValue < s2.strengthValue; };
  Strength.weaker = function(s1, s2) { return s1.strengthValue > s2.strengthValue; };
  Strength.weakestOf = function(s1, s2) { return Strength.weaker(s1, s2) ? s1 : s2; };
  Strength.REQUIRED = new Strength(0, "required");
  Strength.STRONG_PREFERRED = new Strength(1, "strongPreferred");
  Strength.PREFERRED = new Strength(2, "preferred");
  Strength.STRONG_DEFAULT = new Strength(3, "strongDefault");
  Strength.NORMAL = new Strength(4, "normal");
  Strength.WEAK_DEFAULT = new Strength(5, "weakDefault");
  Strength.WEAKEST = new Strength(6, "weakest");

  var DIR_NONE = 0, DIR_BACKWARD = -1, DIR_FORWARD = 1;

  function Variable(name, initialValue) {
    this.value = initialValue || 0;
    this.constraints = [];
    this.determinedBy = null;
    this.mark = 0;
    this.walkStrength = Strength.WEAKEST;
    this.stay = true;
    this.name = name;
  }
  Variable.prototype.addConstraint = function(c) { this.constraints.push(c); };
  Variable.prototype.removeConstraint = function(c) {
    var out = [];
    for (var i = 0; i < this.constraints.length; i++) {
      if (this.constraints[i] !== c) out.push(this.constraints[i]);
    }
    this.constraints = out;
    if (this.determinedBy === c) this.determinedBy = null;
  };

  function Constraint(strength) { this.strength = strength; }
  Constraint.prototype.addConstraint = function(planner) {
    this.addToGraph();
    planner.incrementalAdd(this);
  };
  Constraint.prototype.satisfy = function(mark, planner) {
    this.chooseMethod(mark);
    if (!this.isSatisfied()) {
      if (this.strength === Strength.REQUIRED) throw new Error("Required constraint failed");
      return null;
    }
    this.markInputs(mark);
    var out = this.output();
    var overridden = out.determinedBy;
    if (overridden != null) overridden.markUnsatisfied();
    out.determinedBy = this;
    if (!planner.addPropagate(this, mark)) throw new Error("Cycle encountered");
    out.mark = mark;
    return overridden;
  };
  Constraint.prototype.destroyConstraint = function(planner) {
    if (this.isSatisfied()) planner.incrementalRemove(this);
    else this.removeFromGraph();
  };
  Constraint.prototype.isInput = function() { return false; };

  function UnaryConstraint(v, strength, planner) {
    Constraint.call(this, strength);
    this.myOutput = v;
    this.satisfied = false;
    this.addConstraint(planner);
  }
  UnaryConstraint.prototype = Object.create(Constraint.prototype);
  UnaryConstraint.prototype.addToGraph = function() {
    this.myOutput.addConstraint(this);
    this.satisfied = false;
  };
  UnaryConstraint.prototype.chooseMethod = function(mark) {
    this.satisfied = (this.myOutput.mark !== mark) && Strength.stronger(this.strength, this.myOutput.walkStrength);
  };
  UnaryConstraint.prototype.isSatisfied = function() { return this.satisfied; };
  UnaryConstraint.prototype.markInputs = function() {};
  UnaryConstraint.prototype.output = function() { return this.myOutput; };
  UnaryConstraint.prototype.recalculate = function() {
    this.myOutput.walkStrength = this.strength;
    this.myOutput.stay = !this.isInput();
    if (this.myOutput.stay) this.execute();
  };
  UnaryConstraint.prototype.markUnsatisfied = function() { this.satisfied = false; };
  UnaryConstraint.prototype.inputsKnown = function() { return true; };
  UnaryConstraint.prototype.removeFromGraph = function() {
    if (this.myOutput != null) this.myOutput.removeConstraint(this);
    this.satisfied = false;
  };

  function StayConstraint(v, str, planner) { UnaryConstraint.call(this, v, str, planner); }
  StayConstraint.prototype = Object.create(UnaryConstraint.prototype);
  StayConstraint.prototype.execute = function() {};

  function EditConstraint(v, str, planner) { UnaryConstraint.call(this, v, str, planner); }
  EditConstraint.prototype = Object.create(UnaryConstraint.prototype);
  EditConstraint.prototype.isInput = function() { return true; };
  EditConstraint.prototype.execute = function() {};

  function BinaryConstraint(v1, v2, strength, planner) {
    Constraint.call(this, strength);
    this.v1 = v1;
    this.v2 = v2;
    this.direction = DIR_NONE;
    this.addConstraint(planner);
  }
  BinaryConstraint.prototype = Object.create(Constraint.prototype);
  BinaryConstraint.prototype.chooseMethod = function(mark) {
    if (this.v1.mark === mark) {
      this.direction = (this.v2.mark !== mark && Strength.stronger(this.strength, this.v2.walkStrength)) ? DIR_FORWARD : DIR_NONE;
    }
    if (this.v2.mark === mark) {
      this.direction = (this.v1.mark !== mark && Strength.stronger(this.strength, this.v1.walkStrength)) ? DIR_BACKWARD : DIR_NONE;
    }
    if (Strength.weaker(this.v1.walkStrength, this.v2.walkStrength)) {
      this.direction = Strength.stronger(this.strength, this.v1.walkStrength) ? DIR_BACKWARD : DIR_NONE;
    } else {
      this.direction = Strength.stronger(this.strength, this.v2.walkStrength) ? DIR_FORWARD : DIR_BACKWARD;
    }
  };
  BinaryConstraint.prototype.addToGraph = function() {
    this.v1.addConstraint(this);
    this.v2.addConstraint(this);
    this.direction = DIR_NONE;
  };
  BinaryConstraint.prototype.isSatisfied = function() { return this.direction !== DIR_NONE; };
  BinaryConstraint.prototype.markInputs = function(mark) { this.input().mark = mark; };
  BinaryConstraint.prototype.input = function() { return (this.direction === DIR_FORWARD) ? this.v1 : this.v2; };
  BinaryConstraint.prototype.output = function() { return (this.direction === DIR_FORWARD) ? this.v2 : this.v1; };
  BinaryConstraint.prototype.recalculate = function() {
    var ihn = this.input(), out = this.output();
    out.walkStrength = Strength.weakestOf(this.strength, ihn.walkStrength);
    out.stay = ihn.stay;
    if (out.stay) this.execute();
  };
  BinaryConstraint.prototype.markUnsatisfied = function() { this.direction = DIR_NONE; };
  BinaryConstraint.prototype.inputsKnown = function(mark) {
    var i = this.input();
    return i.mark === mark || i.stay || i.determinedBy == null;
  };
  BinaryConstraint.prototype.removeFromGraph = function() {
    if (this.v1 != null) this.v1.removeConstraint(this);
    if (this.v2 != null) this.v2.removeConstraint(this);
    this.direction = DIR_NONE;
  };

  function EqualityConstraint(v1, v2, strength, planner) {
    BinaryConstraint.call(this, v1, v2, strength, planner);
  }
  EqualityConstraint.prototype = Object.create(BinaryConstraint.prototype);
  EqualityConstraint.prototype.execute = function() {
    this.output().value = this.input().value;
  };

  function ScaleConstraint(src, scale, offset, dest, strength, planner) {
    this.scale = scale;
    this.offset = offset;
    BinaryConstraint.call(this, src, dest, strength, planner);
  }
  ScaleConstraint.prototype = Object.create(BinaryConstraint.prototype);
  ScaleConstraint.prototype.addToGraph = function() {
    BinaryConstraint.prototype.addToGraph.call(this);
    this.scale.addConstraint(this);
    this.offset.addConstraint(this);
  };
  ScaleConstraint.prototype.removeFromGraph = function() {
    BinaryConstraint.prototype.removeFromGraph.call(this);
    if (this.scale != null) this.scale.removeConstraint(this);
    if (this.offset != null) this.offset.removeConstraint(this);
  };
  ScaleConstraint.prototype.markInputs = function(mark) {
    BinaryConstraint.prototype.markInputs.call(this, mark);
    this.scale.mark = this.offset.mark = mark;
  };
  ScaleConstraint.prototype.execute = function() {
    if (this.direction === DIR_FORWARD) {
      this.v2.value = this.v1.value * this.scale.value + this.offset.value;
    } else {
      this.v1.value = (this.v2.value - this.offset.value) / this.scale.value;
    }
  };
  ScaleConstraint.prototype.recalculate = function() {
    var ihn = this.input(), out = this.output();
    out.walkStrength = Strength.weakestOf(this.strength, ihn.walkStrength);
    out.stay = ihn.stay && this.scale.stay && this.offset.stay;
    if (out.stay) this.execute();
  };

  function Planner() { this.currentMark = 0; }
  Planner.prototype.newMark = function() { return ++this.currentMark; };
  Planner.prototype.incrementalAdd = function(c) {
    var mark = this.newMark();
    var overridden = c.satisfy(mark, this);
    while (overridden != null) overridden = overridden.satisfy(mark, this);
  };
  Planner.prototype.incrementalRemove = function(c) {
    var out = c.output();
    c.markUnsatisfied();
    c.removeFromGraph();
    var unsatisfied = this.removePropagateFrom(out);
    var strength = Strength.REQUIRED;
    do {
      for (var i = 0; i < unsatisfied.length; i++) {
        var u = unsatisfied[i];
        if (u.strength === strength) this.incrementalAdd(u);
      }
      if (strength === Strength.REQUIRED) strength = Strength.STRONG_PREFERRED;
      else if (strength === Strength.STRONG_PREFERRED) strength = Strength.PREFERRED;
      else if (strength === Strength.PREFERRED) strength = Strength.STRONG_DEFAULT;
      else if (strength === Strength.STRONG_DEFAULT) strength = Strength.NORMAL;
      else if (strength === Strength.NORMAL) strength = Strength.WEAK_DEFAULT;
      else if (strength === Strength.WEAK_DEFAULT) strength = Strength.WEAKEST;
      else break;
    } while (true);
  };
  Planner.prototype.makePlan = function(sources) {
    var mark = this.newMark();
    var plan = [];
    var todo = sources.slice();
    while (todo.length > 0) {
      var c = todo.pop();
      if (c.output().mark !== mark && c.inputsKnown(mark)) {
        plan.push(c);
        c.output().mark = mark;
        this.addConstraintsConsumingTo(c.output(), todo);
      }
    }
    return plan;
  };
  Planner.prototype.extractPlanFromConstraints = function(constraints) {
    var sources = [];
    for (var i = 0; i < constraints.length; i++) {
      var c = constraints[i];
      if (c.isInput() && c.isSatisfied()) sources.push(c);
    }
    return this.makePlan(sources);
  };
  Planner.prototype.addPropagate = function(c, mark) {
    var todo = [c];
    while (todo.length > 0) {
      var d = todo.pop();
      if (d.output().mark === mark) {
        this.incrementalRemove(c);
        return false;
      }
      d.recalculate();
      this.addConstraintsConsumingTo(d.output(), todo);
    }
    return true;
  };
  Planner.prototype.removePropagateFrom = function(out) {
    out.determinedBy = null;
    out.walkStrength = Strength.WEAKEST;
    out.stay = true;
    var unsatisfied = [];
    var todo = [out];
    while (todo.length > 0) {
      var v = todo.pop();
      for (var i = 0; i < v.constraints.length; i++) {
        var c = v.constraints[i];
        if (!c.isSatisfied()) unsatisfied.push(c);
      }
      var determining = v.determinedBy;
      for (var j = 0; j < v.constraints.length; j++) {
        var next = v.constraints[j];
        if (next !== determining && next.isSatisfied()) {
          next.recalculate();
          todo.push(next.output());
        }
      }
    }
    return unsatisfied;
  };
  Planner.prototype.addConstraintsConsumingTo = function(v, coll) {
    var determining = v.determinedBy;
    for (var i = 0; i < v.constraints.length; i++) {
      var c = v.constraints[i];
      if (c !== determining && c.isSatisfied()) coll.push(c);
    }
  };

  function executePlan(plan) {
    for (var i = 0; i < plan.length; i++) plan[i].execute();
  }

  function change(planner, v, newValue) {
    var edit = new EditConstraint(v, Strength.PREFERRED, planner);
    var plan = planner.extractPlanFromConstraints([edit]);
    for (var i = 0; i < 10; i++) {
      v.value = newValue;
      executePlan(plan);
    }
    edit.destroyConstraint(planner);
  }

  function chainTest(n) {
    var planner = new Planner();
    var prev = null, first = null, last = null;
    for (var i = 0; i <= n; i++) {
      var v = new Variable("v" + i, 0);
      if (prev != null) new EqualityConstraint(prev, v, Strength.REQUIRED, planner);
      if (i === 0) first = v;
      if (i === n) last = v;
      prev = v;
    }
    new StayConstraint(last, Strength.STRONG_DEFAULT, planner);
    var edit = new EditConstraint(first, Strength.PREFERRED, planner);
    var plan = planner.extractPlanFromConstraints([edit]);
    for (var j = 0; j < 100; j++) {
      first.value = j;
      executePlan(plan);
      if (last.value !== j) throw new Error("Chain test failed");
    }
    return last.value;
  }

  function projectionTest(n) {
    var planner = new Planner();
    var scale = new Variable("scale", 10);
    var offset = new Variable("offset", 1000);
    var src = null, dst = null;
    var dests = [];
    for (var i = 0; i < n; i++) {
      src = new Variable("src" + i, i);
      dst = new Variable("dst" + i, i);
      dests.push(dst);
      new StayConstraint(src, Strength.NORMAL, planner);
      new ScaleConstraint(src, scale, offset, dst, Strength.REQUIRED, planner);
    }
    change(planner, src, 17);
    if (dst.value !== 1170) throw new Error("Projection 1 failed: " + dst.value);
    change(planner, dst, 1050);
    if (src.value !== 5) throw new Error("Projection 2 failed: " + src.value);
    change(planner, scale, 5);
    for (var j = 0; j < n - 1; j++) {
      if (dests[j].value !== j * 5 + 1000) throw new Error("Projection 3 failed");
    }
    change(planner, offset, 2000);
    for (var k = 0; k < n - 1; k++) {
      if (dests[k].value !== k * 5 + 2000) throw new Error("Projection 4 failed");
    }
    return dst.value;
  }

  return chainTest(50) + projectionTest(50);
})();
`

func BenchmarkRichards(b *testing.B) {
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}

	b.Run("libcm", func(b *testing.B) {
		v, cfg := newLibcmVM(b)
		if _, err := v.Eval(richardsJS, opts); err != nil {
			b.Fatalf("warmup: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			v.ResetFuel(cfg.FuelLimit)
			if _, err := v.Eval(richardsJS, opts); err != nil {
				b.Fatalf("Eval: %v", err)
			}
		}
	})

	b.Run("goja", func(b *testing.B) {
		rt := goja.New()
		prog, err := goja.Compile("richards.js", richardsJS, true)
		if err != nil {
			b.Fatalf("Compile: %v", err)
		}
		if _, err := rt.RunProgram(prog); err != nil {
			b.Fatalf("warmup: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := rt.RunProgram(prog); err != nil {
				b.Fatalf("RunProgram: %v", err)
			}
		}
	})
}

func BenchmarkDeltaBlue(b *testing.B) {
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}

	b.Run("libcm", func(b *testing.B) {
		v, cfg := newLibcmVM(b)
		if _, err := v.Eval(deltaBlueJS, opts); err != nil {
			b.Fatalf("warmup: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			v.ResetFuel(cfg.FuelLimit)
			if _, err := v.Eval(deltaBlueJS, opts); err != nil {
				b.Fatalf("Eval: %v", err)
			}
		}
	})

	b.Run("goja", func(b *testing.B) {
		rt := goja.New()
		prog, err := goja.Compile("deltablue.js", deltaBlueJS, true)
		if err != nil {
			b.Fatalf("Compile: %v", err)
		}
		if _, err := rt.RunProgram(prog); err != nil {
			b.Fatalf("warmup: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := rt.RunProgram(prog); err != nil {
				b.Fatalf("RunProgram: %v", err)
			}
		}
	})
}

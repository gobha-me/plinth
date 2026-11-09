// SPDX-License-Identifier: MIT
// Shared by production registration and the DB-free bridge fuzz targets.

#include "kernel/js/stdlib_inject.hpp"

#include <quickjs.h>

namespace plinth::js {

auto inject_sync_fn(JSContext* ctx, const char* ns, const char* name,
                    JSCFunction* fn, int argc_hint) -> void {
  JSValue global = JS_GetGlobalObject(ctx);

  // Re-use the namespace when registering its remaining functions.
  JSValue ns_obj = JS_GetPropertyStr(ctx, global, ns);
  if (JS_IsUndefined(ns_obj) || !JS_IsObject(ns_obj)) {
    JS_FreeValue(ctx, ns_obj);
    ns_obj = JS_NewObject(ctx);
    JS_SetPropertyStr(ctx, global, ns, JS_DupValue(ctx, ns_obj));
  }

  JSValue jsfn = JS_NewCFunction(ctx, fn, name, argc_hint);
  JS_SetPropertyStr(ctx, ns_obj, name, jsfn);

  JS_FreeValue(ctx, ns_obj);
  JS_FreeValue(ctx, global);
}

} // namespace plinth::js
